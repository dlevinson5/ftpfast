package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"ftpfast"
	"ftpfast/src/config"
	"ftpfast/src/ftp"
	"ftpfast/src/multipart"
)

const (
	exitOK       = 0
	exitConfAuth = 1
	exitTransfer = 2
	exitAborted  = 3
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	ctx, cancel := context.WithCancel(ctx)
	sigint := make(chan os.Signal, 1)
	signal.Notify(sigint, os.Interrupt)
	go func() {
		for range sigint {
			// The interactive shell claims Ctrl-C to cancel the running transfer.
			if !interrupts.fire() {
				cancel()
			}
		}
	}()
	code := runCLI(ctx, os.Args[1:], os.Stdout, os.Stderr)
	cancel()
	stop()
	os.Exit(code)
}

// stdin is the interactive shell's input; tests replace it.
var stdin io.Reader = os.Stdin

var subcommands = map[string]bool{
	"ls": true, "get": true, "put": true, "rm": true, "mkdir": true,
	"resume": true, "status": true, "abort": true, "shell": true, "cp": true, "mv": true,
}

func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ftpfast", flag.ContinueOnError)
	fs.SetOutput(stderr)

	showCfg := fs.Bool("show-config", false, "print the effective settings (password never shown) and exit")
	host := fs.String("host", "", "FTP server host override")
	port := fs.Int("port", 0, "FTP server port override")
	user := fs.String("user", "", "FTP username override")
	passFile := fs.String("password-file", "", "path to file containing FTP password")
	passwordFlag := fs.String("password", "", "FTP password (visible in the process list; prefer --password-file or FTPFAST_PASSWORD)")
	profile := fs.String("profile", "", "resume-state profile name (default \"default\")")
	tlsMin := fs.String("tls-min-version", "", "minimum TLS version: 1.2 or 1.3 (default 1.2)")
	upConc := fs.Int("upload-concurrency", 0, "parallel upload workers (default 16)")
	downConc := fs.Int("download-concurrency", 0, "parallel download workers (default 16)")
	noXMP := fs.Bool("no-xmp", false, "do not use the multipart extensions; uploads use plain FTP")
	stateDir := fs.String("state-dir", "", "directory for resume state (default: temp dir)")
	useTLS := fs.Bool("tls", false, "force Explicit FTPS enabled")
	noTLS := fs.Bool("no-tls", false, "disable TLS (plaintext FTP)")
	insecure := fs.Bool("insecure", false, "skip server TLS certificate verification")
	partMiB := fs.Int64("part-size-mib", 0, "part size in MiB (5..5120)")
	conc := fs.Int("concurrency", 0, "upload/download worker concurrency override")
	noProg := fs.Bool("no-progress", false, "disable stderr progress output")
	noMP := fs.Bool("no-multipart", false, "use plain single-stream FTP for uploads and downloads")

	showVersion := fs.Bool("version", false, "print version and exit")
	fs.Usage = func() { printUsage(stderr); fs.PrintDefaults() }

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitConfAuth
	}
	if *showVersion {
		fmt.Fprintln(stdout, ftpfast.ClientBanner())
		return exitOK
	}
	rest := fs.Args()
	if len(rest) == 0 && !*showCfg {
		fs.Usage()
		return exitOK
	}
	interactive := len(rest) == 0 || rest[0] == "shell" || !subcommands[rest[0]]
	var hostArg string
	var portArg int
	if interactive && len(rest) > 0 && rest[0] != "shell" {
		// ftp(1)-style: ftpfast [flags] host [port]
		if len(rest) > 2 {
			printUsage(stderr)
			return exitConfAuth
		}
		hostArg = rest[0]
		if len(rest) == 2 {
			p, perr := strconv.Atoi(rest[1])
			if perr != nil || p < 1 || p > 65535 {
				fmt.Fprintf(stderr, "ftpfast: %s: bad port number\n", rest[1])
				return exitConfAuth
			}
			portArg = p
		}
	}

	cfg := config.DefaultClientConfig()

	if hostArg != "" {
		cfg.Connection.Host = hostArg
	}
	if portArg > 0 {
		cfg.Connection.Port = portArg
	}
	if *host != "" {
		cfg.Connection.Host = *host
	}
	if *port > 0 {
		cfg.Connection.Port = *port
	}
	if *user != "" {
		cfg.Connection.Username = *user
	}
	if *passFile != "" {
		cfg.Connection.PasswordFile = *passFile
	}
	if *useTLS {
		cfg.Connection.TLS = true
	}
	if *noTLS {
		cfg.Connection.TLS = false
	}
	if *insecure {
		cfg.Connection.InsecureSkipVerify = true
	}
	if *profile != "" {
		cfg.Profile = *profile
	}
	if *tlsMin != "" {
		cfg.Connection.TLSMinVersion = *tlsMin
	}
	if *upConc > 0 {
		cfg.Transfer.UploadConcurrency = *upConc
	}
	if *downConc > 0 {
		cfg.Transfer.DownloadConcurrency = *downConc
	}
	if *noXMP {
		cfg.Transfer.UseXMPExtensions = false
	}
	if *stateDir != "" {
		cfg.State.ManifestDir = filepath.Join(*stateDir, "manifests")
		cfg.State.DBPath = filepath.Join(*stateDir, "resume.db")
	}
	if *partMiB > 0 {
		cfg.Transfer.PartSizeMiB = *partMiB
	}
	if *conc > 0 {
		cfg.Transfer.UploadConcurrency = *conc
		cfg.Transfer.DownloadConcurrency = *conc
	}
	if *noProg {
		cfg.Transfer.Progress = false
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(stderr, "config validation error: %v\n", err)
		return exitConfAuth
	}

	if *showCfg {
		printConfig(stdout, cfg)
		return exitOK
	}

	password, err := resolvePassword(cfg.Connection.PasswordFile)
	if *passwordFlag != "" {
		password, err = *passwordFlag, nil
	}
	if err != nil {
		fmt.Fprintf(stderr, "authentication config error: %v\n", err)
		return exitConfAuth
	}

	var onProg func(done, total int64)
	if cfg.Transfer.Progress {
		onProg = newProgress(stderr)
	}

	mk := func(c *config.ClientConfig, pw string) (*multipart.ClientCoordinator, error) {
		return multipart.NewClientCoordinator(multipart.ClientOptions{
			Dial: ftp.DialOptions{
				Host:               c.Connection.Host,
				Port:               c.Connection.Port,
				Username:           c.Connection.Username,
				Password:           pw,
				UseTLS:             c.Connection.TLS,
				TLSMinVersion:      c.TLSMinVersionVal,
				InsecureSkipVerify: c.Connection.InsecureSkipVerify,
				Timeout:            30 * time.Second,
			},
			PartSize:            c.Transfer.PartSizeMiB << 20,
			UploadConcurrency:   c.Transfer.UploadConcurrency,
			DownloadConcurrency: c.Transfer.DownloadConcurrency,
			UseXMP:              c.Transfer.UseXMPExtensions,
			DisableMultipart:    *noMP,
			ManifestDir:         c.State.ManifestDir,
			DBPath:              c.State.DBPath,
			Profile:             c.Profile,
			OnProgress:          onProg,
		})
	}
	coord, err := mk(cfg, password)
	if err != nil {
		fmt.Fprintf(stderr, "state initialization error: %v\n", err)
		return exitConfAuth
	}

	if interactive {
		return runShell(ctx, coord, cfg.Connection.Host, cfg.Connection.Port, cfg.Connection.Username, stdin, stdout, stderr, *noMP)
	}

	subcmd := rest[0]
	subArgs := rest[1:]

	env := &urlEnv{cfg: cfg, password: password, mk: mk}
	handled, runErr := dispatchURLCommand(ctx, env, subcmd, subArgs, stdout)
	if !handled {
		runErr = dispatchSubcommand(ctx, coord, subcmd, subArgs, stdout, stderr)
	}
	if runErr != nil {
		code := classifyExitCode(ctx, runErr)
		fmt.Fprintf(stderr, "error: %v\n", runErr)
		return code
	}
	return exitOK
}

var errUsage = errors.New("invalid command arguments")

func dispatchSubcommand(ctx context.Context, coord *multipart.ClientCoordinator, subcmd string, args []string, stdout, _ io.Writer) error {
	switch subcmd {
	case "ls":
		remote := ""
		if len(args) > 1 {
			return fmt.Errorf("%w: usage: ftpfast ls [remote_path]", errUsage)
		}
		if len(args) == 1 {
			remote = args[0]
		}
		cl, err := coord.Dial(ctx)
		if err != nil {
			return err
		}
		defer cl.Close()
		lines, err := cl.List(ctx, remote)
		if err != nil {
			return err
		}
		for _, l := range lines {
			fmt.Fprintln(stdout, l)
		}
		return nil

	case "get":
		if len(args) < 1 || len(args) > 2 {
			return fmt.Errorf("%w: usage: ftpfast get <remote_path> [local_path]", errUsage)
		}
		remote := args[0]
		local := ""
		if len(args) == 2 {
			local = args[1]
		} else {
			local = path.Base(remote)
			if local == "" || local == "/" || local == "." {
				return fmt.Errorf("%w: explicit local_path required for %q", errUsage, remote)
			}
		}
		res, err := coord.Download(ctx, remote, local, false)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "downloaded %s -> %s (%d bytes, %d parts, %s)\n",
			res.RemotePath, res.LocalPath, res.Bytes, res.Parts, res.Mode)
		return nil

	case "put":
		if len(args) != 2 {
			return fmt.Errorf("%w: usage: ftpfast put <local_path> <remote_path>", errUsage)
		}
		res, err := coord.Upload(ctx, args[0], args[1])
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "uploaded %s -> %s (%d bytes, %d parts, %s)\n",
			res.LocalPath, res.RemotePath, res.Bytes, res.Parts, res.Mode)
		return nil

	case "rm":
		dirMode := false
		var targets []string
		for _, a := range args {
			if a == "-d" {
				dirMode = true
			} else {
				targets = append(targets, a)
			}
		}
		if len(targets) != 1 {
			return fmt.Errorf("%w: usage: ftpfast rm [-d] <remote_path>", errUsage)
		}
		cl, err := coord.Dial(ctx)
		if err != nil {
			return err
		}
		defer cl.Close()
		if dirMode {
			if err := cl.RemoveDir(targets[0]); err != nil {
				return err
			}
		} else {
			if err := cl.Remove(targets[0]); err != nil {
				return err
			}
		}
		fmt.Fprintf(stdout, "removed %s\n", targets[0])
		return nil

	case "mkdir":
		parents := false
		var targets []string
		for _, a := range args {
			if a == "-p" {
				parents = true
			} else {
				targets = append(targets, a)
			}
		}
		if len(targets) != 1 {
			return fmt.Errorf("%w: usage: ftpfast mkdir [-p] <remote_path>", errUsage)
		}
		cl, err := coord.Dial(ctx)
		if err != nil {
			return err
		}
		defer cl.Close()
		if parents {
			if err := cl.MkdirAll(targets[0]); err != nil {
				return err
			}
		} else {
			if err := cl.Mkdir(targets[0]); err != nil {
				return err
			}
		}
		fmt.Fprintf(stdout, "created %s\n", targets[0])
		return nil

	case "resume":
		if len(args) > 2 {
			return fmt.Errorf("%w: usage: ftpfast resume [local_path_or_upload_id] [remote_path]", errUsage)
		}
		var target, remote string
		if len(args) >= 1 {
			target = args[0]
		}
		if len(args) == 2 {
			remote = args[1]
		}
		results, err := coord.Resume(ctx, target, remote)
		if err != nil {
			return err
		}
		for _, res := range results {
			fmt.Fprintf(stdout, "resumed %s (%s <-> %s, %d bytes)\n",
				res.Direction, res.LocalPath, res.RemotePath, res.Bytes)
		}
		return nil

	case "status":
		if len(args) > 1 {
			return fmt.Errorf("%w: usage: ftpfast status [remote_path]", errUsage)
		}
		remote := ""
		if len(args) == 1 {
			remote = args[0]
		}
		rep, entries, err := coord.Status(ctx, remote)
		if err != nil {
			return err
		}
		out := map[string]any{
			"server": rep,
			"local":  entries,
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)

	case "abort":
		if len(args) != 1 {
			return fmt.Errorf("%w: usage: ftpfast abort <remote_path>", errUsage)
		}
		id, err := coord.Abort(ctx, args[0])
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "aborted %s (upload_id=%s)\n", args[0], id)
		return nil

	default:
		return fmt.Errorf("%w: unknown subcommand %q", errUsage, subcmd)
	}
}

func resolvePassword(passwordFile string) (string, error) {
	if passwordFile != "" {
		raw, err := os.ReadFile(filepath.Clean(passwordFile))
		if err != nil {
			return "", fmt.Errorf("read password file %s: %w", passwordFile, err)
		}
		return strings.TrimRight(string(raw), "\r\n"), nil
	}
	return os.Getenv("FTPFAST_PASSWORD"), nil
}

func classifyExitCode(ctx context.Context, err error) int {
	if ctx.Err() != nil || errors.Is(err, multipart.ErrAborted) || errors.Is(err, context.Canceled) {
		return exitAborted
	}
	if errors.Is(err, errUsage) || errors.Is(err, ftp.ErrAuthFailed) || errors.Is(err, ftp.ErrTLSFailed) {
		return exitConfAuth
	}
	return exitTransfer
}

// printConfig shows the effective settings; the password itself is never read or shown.
func printConfig(w io.Writer, cfg *config.ClientConfig) {
	c, t, s := cfg.Connection, cfg.Transfer, cfg.State
	fmt.Fprintln(w, "# effective settings (command-line options over built-in defaults)")
	fmt.Fprintf(w, "profile: %q\n", cfg.Profile)
	fmt.Fprintln(w, "connection:")
	fmt.Fprintf(w, "  host: %q\n  port: %d\n  username: %q\n  password_file: %q\n", c.Host, c.Port, c.Username, c.PasswordFile)
	fmt.Fprintf(w, "  tls: %t\n  tls_min_version: %q\n  insecure_skip_verify: %t\n", c.TLS, c.TLSMinVersion, c.InsecureSkipVerify)
	fmt.Fprintln(w, "transfer:")
	fmt.Fprintf(w, "  part_size_mib: %d\n  upload_concurrency: %d\n  download_concurrency: %d\n", t.PartSizeMiB, t.UploadConcurrency, t.DownloadConcurrency)
	fmt.Fprintf(w, "  use_xmp_extensions: %t\n  progress: %t\n", t.UseXMPExtensions, t.Progress)
	fmt.Fprintln(w, "state:")
	fmt.Fprintf(w, "  manifest_dir: %q\n  db_path: %q\n", s.ManifestDir, s.DBPath)
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, ftpfast.ClientBanner())
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage: ftpfast [flags] [host [port]]                 interactive ftp-style shell")
	fmt.Fprintln(w, "       ftpfast [flags] <ls|get|put|rm|mkdir|resume|status|abort> [args...]")
	fmt.Fprintln(w, "       ftpfast [flags] <cp|mv> <src> <dest>   (local path or ftp://[user[:pass]@]host[:port]/path)")
	fmt.Fprintln(w, "       ftpfast [flags] <ls|rm> ftp://[user[:pass]@]host[:port]/path")
}
