package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"ftpfast/internal/ftp"
	"ftpfast/internal/multipart"
)

const shellPrompt = "ftpfast> "

// interruptRouter lets the interactive shell turn Ctrl-C into "cancel the
// running transfer" instead of terminating the process.
type interruptRouter struct {
	mu sync.Mutex
	fn func()
}

func (r *interruptRouter) set(fn func()) {
	r.mu.Lock()
	r.fn = fn
	r.mu.Unlock()
}

// fire runs the installed handler and reports whether one was installed.
func (r *interruptRouter) fire() bool {
	r.mu.Lock()
	fn := r.fn
	r.mu.Unlock()
	if fn == nil {
		return false
	}
	fn()
	return true
}

var interrupts = &interruptRouter{}

// shell is an interactive, ftp(1)-style session. Plain FTP commands run on a
// persistent control connection; get/put/mget/mput go through the multipart
// coordinator, which parallelises large transfers and falls back to normal
// single-stream FTP when the server lacks the X-MP extension.
type shell struct {
	ctx    context.Context
	coord  *multipart.ClientCoordinator
	ctl    *ftp.Client
	cwd    string
	host   string
	port   int
	user   string
	in     *bufio.Reader
	out    io.Writer
	errw   io.Writer
	prompt bool // confirm each file in mget/mput/mdelete
	plain  bool // multipart disabled: plain single-stream FTP transfers
}

type shellCmd struct {
	min, max int // argument count bounds; max < 0 means unlimited
	usage    string
	help     string
	run      func(s *shell, args []string) error
}

var shellCmds map[string]*shellCmd

func init() {
	shellCmds = map[string]*shellCmd{
		"ls":        {0, -1, "ls [remote-path]", "list contents of remote directory", (*shell).cmdLs},
		"dir":       {0, -1, "dir [remote-path]", "list contents of remote directory", (*shell).cmdLs},
		"nlist":     {0, 1, "nlist [remote-path]", "list names in remote directory", (*shell).cmdNlist},
		"pwd":       {0, 0, "pwd", "print remote working directory", (*shell).cmdPwd},
		"cd":        {0, 1, "cd remote-directory", "change remote working directory", (*shell).cmdCd},
		"cdup":      {0, 0, "cdup", "change to parent remote directory", (*shell).cmdCdup},
		"lcd":       {0, 1, "lcd [local-directory]", "change local working directory", (*shell).cmdLcd},
		"get":       {1, 2, "get remote-file [local-file]", "receive file (multipart when supported)", (*shell).cmdGet},
		"recv":      {1, 2, "recv remote-file [local-file]", "receive file (multipart when supported)", (*shell).cmdGet},
		"put":       {1, 2, "put local-file [remote-file]", "send file (multipart when supported)", (*shell).cmdPut},
		"send":      {1, 2, "send local-file [remote-file]", "send file (multipart when supported)", (*shell).cmdPut},
		"mget":      {1, -1, "mget remote-pattern...", "receive multiple files", (*shell).cmdMget},
		"mput":      {1, -1, "mput local-pattern...", "send multiple files", (*shell).cmdMput},
		"mdelete":   {1, -1, "mdelete remote-pattern...", "delete multiple remote files", (*shell).cmdMdelete},
		"delete":    {1, 1, "delete remote-file", "delete remote file", (*shell).cmdDelete},
		"mkdir":     {1, 1, "mkdir directory-name", "make directory on the remote machine", (*shell).cmdMkdir},
		"rmdir":     {1, 1, "rmdir directory-name", "remove directory on the remote machine", (*shell).cmdRmdir},
		"rename":    {2, 2, "rename from-name to-name", "rename remote file", (*shell).cmdRename},
		"size":      {1, 1, "size remote-file", "show size of remote file", (*shell).cmdSize},
		"binary":    {0, 0, "binary", "set binary transfer type (the only type used)", (*shell).cmdBinary},
		"ascii":     {0, 0, "ascii", "not supported; transfers are always binary", (*shell).cmdAscii},
		"type":      {0, 1, "type [ascii|binary]", "show or set transfer type", (*shell).cmdType},
		"prompt":    {0, 0, "prompt", "toggle interactive prompting for multiple transfers", (*shell).cmdPrompt},
		"multipart": {0, 1, "multipart [on|off]", "use parallel multipart transfers (on) or plain single-stream FTP (off)", (*shell).cmdMultipart},
		"status":    {0, 0, "status", "show current connection status", (*shell).cmdStatus},
		"mpstatus":  {0, 1, "mpstatus [remote-file]", "show multipart upload status (JSON)", (*shell).cmdMpStatus},
		"resume":    {0, 2, "resume [local-path-or-upload-id [remote-path]]", "resume interrupted transfers", (*shell).cmdResume},
		"abort":     {1, 1, "abort remote-file", "abort a multipart upload and purge its state", (*shell).cmdAbort},
		"help":      {0, 1, "help [command]", "print local help information", (*shell).cmdHelp},
	}
	shellCmds["?"] = shellCmds["help"]
	shellCmds["mls"] = shellCmds["nlist"]
}

// runShell connects, then reads commands from in until quit or EOF.
func runShell(ctx context.Context, coord *multipart.ClientCoordinator, host string, port int, user string, in io.Reader, out, errw io.Writer, plain bool) int {
	s := &shell{ctx: ctx, coord: coord, host: host, port: port, user: user,
		in: bufio.NewReader(in), out: out, errw: errw, prompt: true, plain: plain}
	ctl, err := coord.Dial(ctx)
	if err != nil {
		fmt.Fprintf(errw, "ftpfast: cannot connect to %s:%d: %v\n", host, port, err)
		return classifyExitCode(ctx, err)
	}
	s.ctl = ctl
	defer func() { _ = s.ctl.Close() }()
	if s.cwd, err = ctl.Pwd(); err != nil {
		s.cwd = "/"
	}
	fmt.Fprintf(out, "Connected to %s.\n230 User %s logged in.\n", host, user)

	for {
		interrupts.set(func() { fmt.Fprint(out, "\n"+shellPrompt) })
		fmt.Fprint(out, shellPrompt)
		line, err := s.in.ReadString('\n')
		if err != nil && strings.TrimSpace(line) == "" {
			if err == io.EOF {
				fmt.Fprintln(out)
			}
			break
		}
		args, perr := splitArgs(line)
		if perr != nil {
			fmt.Fprintf(errw, "?%v\n", perr)
			continue
		}
		if len(args) == 0 {
			continue
		}
		name := strings.ToLower(args[0])
		if name == "quit" || name == "bye" || name == "exit" {
			fmt.Fprintln(out, "221 Goodbye.")
			break
		}
		cctx, cancel := context.WithCancel(ctx)
		interrupts.set(cancel)
		s.runOne(cctx, name, args)
		cancel()
		if ctx.Err() != nil {
			break
		}
	}
	interrupts.set(nil)
	return exitOK
}

func (s *shell) runOne(ctx context.Context, name string, args []string) {
	prev := s.ctx
	s.ctx = ctx
	defer func() { s.ctx = prev }()

	if strings.HasPrefix(args[0], "!") {
		s.localShell(strings.TrimSpace(strings.TrimPrefix(strings.Join(args, " "), "!")))
		return
	}
	c, ok := shellCmds[name]
	if !ok {
		fmt.Fprintf(s.errw, "?Invalid command: %s\n", args[0])
		return
	}
	a := args[1:]
	if len(a) < c.min || (c.max >= 0 && len(a) > c.max) {
		fmt.Fprintf(s.errw, "usage: %s\n", c.usage)
		return
	}
	if err := c.run(s, a); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, multipart.ErrAborted) {
			fmt.Fprintln(s.errw, "\n?Transfer interrupted")
			return
		}
		fmt.Fprintf(s.errw, "?%v\n", err)
	}
}

// conn returns a healthy control connection, redialing and restoring the
// working directory if the server dropped an idle session.
func (s *shell) conn() (*ftp.Client, error) {
	if s.ctl != nil && s.ctl.Noop() == nil {
		return s.ctl, nil
	}
	if s.ctl != nil {
		_ = s.ctl.Close()
		s.ctl = nil
	}
	cl, err := s.coord.Dial(s.ctx)
	if err != nil {
		return nil, err
	}
	if s.cwd != "" && s.cwd != "/" {
		if err := cl.Cwd(s.cwd); err != nil {
			_ = cl.Close()
			return nil, err
		}
	}
	s.ctl = cl
	fmt.Fprintln(s.out, "(reconnected)")
	return cl, nil
}

func (s *shell) remote(p string) string {
	if strings.HasPrefix(p, "/") {
		return path.Clean(p)
	}
	return path.Join(s.cwd, p)
}

func (s *shell) printListing(lines []string) {
	for _, l := range lines {
		fmt.Fprintln(s.out, l)
	}
}

func (s *shell) cmdLs(args []string) error {
	var target string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && target == "" {
			target = a
		}
	}
	cl, err := s.conn()
	if err != nil {
		return err
	}
	lines, err := cl.List(s.ctx, target)
	if err != nil {
		return err
	}
	s.printListing(lines)
	return nil
}

func (s *shell) cmdNlist(args []string) error {
	target := ""
	if len(args) == 1 {
		target = args[0]
	}
	cl, err := s.conn()
	if err != nil {
		return err
	}
	lines, err := cl.Nlst(s.ctx, target)
	if err != nil {
		return err
	}
	s.printListing(lines)
	return nil
}

func (s *shell) cmdPwd([]string) error {
	cl, err := s.conn()
	if err != nil {
		return err
	}
	if s.cwd, err = cl.Pwd(); err != nil {
		return err
	}
	fmt.Fprintf(s.out, "Remote directory: %s\n", s.cwd)
	return nil
}

func (s *shell) cmdCd(args []string) error {
	target := "/"
	if len(args) == 1 {
		target = args[0]
	}
	cl, err := s.conn()
	if err != nil {
		return err
	}
	if err := cl.Cwd(target); err != nil {
		return err
	}
	if s.cwd, err = cl.Pwd(); err != nil {
		return err
	}
	return nil
}

func (s *shell) cmdCdup([]string) error {
	cl, err := s.conn()
	if err != nil {
		return err
	}
	if err := cl.Cdup(); err != nil {
		return err
	}
	s.cwd, err = cl.Pwd()
	return err
}

func (s *shell) cmdLcd(args []string) error {
	dir := ""
	if len(args) == 1 {
		dir = args[0]
	} else if home, err := os.UserHomeDir(); err == nil {
		dir = home
	}
	if strings.HasPrefix(dir, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, strings.TrimPrefix(dir, "~"))
		}
	}
	if err := os.Chdir(dir); err != nil {
		return err
	}
	wd, _ := os.Getwd()
	fmt.Fprintf(s.out, "Local directory now %s\n", wd)
	return nil
}

func (s *shell) download(remote, local string) error {
	if local == "" {
		local = path.Base(remote)
	}
	abs, err := filepath.Abs(local)
	if err != nil {
		return err
	}
	fmt.Fprintf(s.out, "remote: %s local: %s\n", remote, local)
	res, err := s.coord.Download(s.ctx, s.remote(remote), abs, false)
	if err != nil {
		return err
	}
	s.printStats("received", res)
	return nil
}

func (s *shell) upload(local, remote string) error {
	if remote == "" {
		remote = filepath.Base(local)
	}
	abs, err := filepath.Abs(local)
	if err != nil {
		return err
	}
	fmt.Fprintf(s.out, "local: %s remote: %s\n", local, remote)
	res, err := s.coord.Upload(s.ctx, abs, s.remote(remote))
	if err != nil {
		return err
	}
	s.printStats("sent", res)
	return nil
}

func (s *shell) printStats(verb string, res *multipart.TransferResult) {
	secs := res.Duration.Seconds()
	rate := 0.0
	if secs > 0 {
		rate = float64(res.Bytes) / 1024 / secs
	}
	fmt.Fprintf(s.out, "%d bytes %s in %.3g secs (%.1f Kbytes/sec) [%s, %d parts]\n",
		res.Bytes, verb, secs, rate, res.Mode, res.Parts)
}

func (s *shell) cmdGet(args []string) error {
	local := ""
	if len(args) == 2 {
		local = args[1]
	}
	return s.download(args[0], local)
}

func (s *shell) cmdPut(args []string) error {
	remote := ""
	if len(args) == 2 {
		remote = args[1]
	}
	return s.upload(args[0], remote)
}

// confirm implements ftp(1)'s per-file prompt for multi-file commands.
func (s *shell) confirm(verb, name string) bool {
	if !s.prompt {
		return true
	}
	fmt.Fprintf(s.out, "%s %s? ", verb, name)
	line, _ := s.in.ReadString('\n')
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes"
}

// expandRemote resolves a glob pattern against the remote directory.
func (s *shell) expandRemote(pattern string) ([]string, error) {
	if !strings.ContainsAny(pattern, "*?[") {
		return []string{pattern}, nil
	}
	dir, base := path.Split(pattern)
	cl, err := s.conn()
	if err != nil {
		return nil, err
	}
	names, err := cl.Nlst(s.ctx, strings.TrimSuffix(dir, "/"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range names {
		b := path.Base(n)
		if ok, _ := path.Match(base, b); ok {
			out = append(out, path.Join(dir, b))
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *shell) cmdMget(args []string) error {
	for _, pat := range args {
		matches, err := s.expandRemote(pat)
		if err != nil {
			return err
		}
		for _, m := range matches {
			if !s.confirm("mget", m) {
				continue
			}
			if err := s.download(m, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *shell) cmdMput(args []string) error {
	for _, pat := range args {
		matches, err := filepath.Glob(pat)
		if err != nil {
			return err
		}
		if len(matches) == 0 {
			fmt.Fprintf(s.errw, "?%s: no match\n", pat)
			continue
		}
		for _, m := range matches {
			if fi, err := os.Stat(m); err != nil || fi.IsDir() {
				continue
			}
			if !s.confirm("mput", m) {
				continue
			}
			if err := s.upload(m, filepath.Base(m)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *shell) cmdMdelete(args []string) error {
	for _, pat := range args {
		matches, err := s.expandRemote(pat)
		if err != nil {
			return err
		}
		for _, m := range matches {
			if !s.confirm("mdelete", m) {
				continue
			}
			if err := s.cmdDelete([]string{m}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *shell) simple(f func(cl *ftp.Client) error, okMsg string) error {
	cl, err := s.conn()
	if err != nil {
		return err
	}
	if err := f(cl); err != nil {
		return err
	}
	if okMsg != "" {
		fmt.Fprintln(s.out, okMsg)
	}
	return nil
}

func (s *shell) cmdDelete(a []string) error {
	return s.simple(func(cl *ftp.Client) error { return cl.Remove(a[0]) }, "250 File deleted.")
}

func (s *shell) cmdMkdir(a []string) error {
	return s.simple(func(cl *ftp.Client) error { return cl.Mkdir(a[0]) }, fmt.Sprintf("257 %q directory created.", s.remote(a[0])))
}

func (s *shell) cmdRmdir(a []string) error {
	return s.simple(func(cl *ftp.Client) error { return cl.RemoveDir(a[0]) }, "250 Directory removed.")
}

func (s *shell) cmdRename(a []string) error {
	return s.simple(func(cl *ftp.Client) error { return cl.Rename(a[0], a[1]) }, "250 Rename successful.")
}

func (s *shell) cmdSize(a []string) error {
	cl, err := s.conn()
	if err != nil {
		return err
	}
	n, err := cl.Size(a[0])
	if err != nil {
		return err
	}
	fmt.Fprintf(s.out, "213 %d\n", n)
	return nil
}

func (s *shell) cmdBinary([]string) error {
	fmt.Fprintln(s.out, "200 Type set to I.")
	return nil
}

func (s *shell) cmdAscii([]string) error {
	fmt.Fprintln(s.out, "ascii mode is not supported; transfers are always binary (type I).")
	return nil
}

func (s *shell) cmdType(a []string) error {
	if len(a) == 0 {
		fmt.Fprintln(s.out, "Using binary mode to transfer files.")
		return nil
	}
	switch strings.ToLower(a[0]) {
	case "binary", "image", "i":
		return s.cmdBinary(nil)
	case "ascii", "a":
		return s.cmdAscii(nil)
	}
	return fmt.Errorf("%s: unknown mode", a[0])
}

func (s *shell) cmdPrompt([]string) error {
	s.prompt = !s.prompt
	state := "off"
	if s.prompt {
		state = "on"
	}
	fmt.Fprintf(s.out, "Interactive mode %s.\n", state)
	return nil
}

func (s *shell) transferMode() string {
	if s.plain {
		return "plain single-stream FTP"
	}
	return "multipart (parallel) when supported"
}

func (s *shell) cmdMultipart(a []string) error {
	if len(a) == 1 {
		switch strings.ToLower(a[0]) {
		case "on":
			s.plain = false
		case "off":
			s.plain = true
		default:
			return fmt.Errorf("usage: multipart [on|off]")
		}
		s.coord.SetDisableMultipart(s.plain)
	}
	fmt.Fprintf(s.out, "Transfers: %s.\n", s.transferMode())
	return nil
}

func (s *shell) cmdStatus([]string) error {
	fmt.Fprintf(s.out, "Connected to %s:%d as %s.\nRemote directory: %s\nType: binary; transfers: %s\nPrompting: %v\n",
		s.host, s.port, s.user, s.cwd, s.transferMode(), s.prompt)
	return nil
}

func (s *shell) cmdMpStatus(a []string) error {
	if len(a) == 1 {
		a = []string{s.remote(a[0])}
	}
	return dispatchSubcommand(s.ctx, s.coord, "status", a, s.out, s.errw)
}

func (s *shell) cmdResume(a []string) error {
	return dispatchSubcommand(s.ctx, s.coord, "resume", a, s.out, s.errw)
}

func (s *shell) cmdAbort(a []string) error {
	return dispatchSubcommand(s.ctx, s.coord, "abort", []string{s.remote(a[0])}, s.out, s.errw)
}

func (s *shell) cmdHelp(a []string) error {
	if len(a) == 1 {
		c, ok := shellCmds[strings.ToLower(a[0])]
		if !ok {
			return fmt.Errorf("?Invalid help command %s", a[0])
		}
		fmt.Fprintf(s.out, "%-10s\t%s\n", strings.Fields(c.usage)[0], c.help)
		return nil
	}
	seen := map[*shellCmd]bool{}
	var names []string
	for n, c := range shellCmds {
		if !seen[c] && n == strings.Fields(c.usage)[0] {
			seen[c] = true
			names = append(names, n)
		}
	}
	sort.Strings(names)
	fmt.Fprintln(s.out, "Commands are:")
	fmt.Fprintln(s.out)
	for i, n := range names {
		fmt.Fprintf(s.out, "%-12s", n)
		if (i+1)%6 == 0 {
			fmt.Fprintln(s.out)
		}
	}
	fmt.Fprintln(s.out, "quit        bye         exit        !")
	return nil
}

func (s *shell) localShell(cmdline string) {
	if cmdline == "" {
		cmdline = os.Getenv("SHELL")
		if cmdline == "" {
			cmdline = "sh"
		}
	}
	c := exec.CommandContext(s.ctx, "sh", "-c", cmdline)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, s.out, s.errw
	if err := c.Run(); err != nil {
		fmt.Fprintf(s.errw, "?%v\n", err)
	}
}

// splitArgs tokenises a command line, honouring double/single quotes and backslash escapes.
func splitArgs(line string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inTok := false
	var quote rune
	esc := false
	for _, r := range strings.TrimRight(line, "\r\n") {
		switch {
		case esc:
			cur.WriteRune(r)
			esc = false
		case r == '\\' && quote != '\'':
			esc, inTok = true, true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, inTok = r, true
		case r == ' ' || r == '\t':
			if inTok {
				args = append(args, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteRune(r)
			inTok = true
		}
	}
	if quote != 0 {
		return nil, errors.New("unbalanced quote")
	}
	if inTok {
		args = append(args, cur.String())
	}
	return args, nil
}
