package main

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"ftpfast/internal/config"
	"ftpfast/internal/multipart"
)

// urlEnv builds coordinators for ftp:// and ftps:// URLs given on the command line.
type urlEnv struct {
	cfg      *config.ClientConfig
	password string
	mk       func(*config.ClientConfig, string) (*multipart.ClientCoordinator, error)
}

// endpoint is either a local path or a remote file on some FTP server.
type endpoint struct {
	remote bool
	local  string
	path   string
	cfg    *config.ClientConfig
	pw     string
}

func isURL(s string) bool {
	l := strings.ToLower(s)
	return strings.HasPrefix(l, "ftp://") || strings.HasPrefix(l, "ftps://")
}

// parse turns ftp://[user[:password]@]host[:port]/path into an endpoint. Missing credentials
// fall back to the configured user and password; a missing port is the configured port when
// the host matches the configured host, otherwise 21. ftps:// forces TLS.
func (e *urlEnv) parse(arg string) (endpoint, error) {
	if !isURL(arg) {
		return endpoint{local: arg}, nil
	}
	u, err := url.Parse(arg)
	if err != nil {
		return endpoint{}, fmt.Errorf("%w: bad URL: %v", errUsage, err)
	}
	if u.Hostname() == "" {
		return endpoint{}, fmt.Errorf("%w: URL %q has no host", errUsage, arg)
	}
	c := *e.cfg
	pw := e.password
	if u.Hostname() != e.cfg.Connection.Host {
		c.Connection.Port = 21
	}
	c.Connection.Host = u.Hostname()
	if ps := u.Port(); ps != "" {
		p, perr := strconv.Atoi(ps)
		if perr != nil || p < 1 || p > 65535 {
			return endpoint{}, fmt.Errorf("%w: bad port in URL %q", errUsage, arg)
		}
		c.Connection.Port = p
	}
	if u.User != nil {
		c.Connection.Username = u.User.Username()
		if p, ok := u.User.Password(); ok {
			pw = p
		}
	}
	if strings.EqualFold(u.Scheme, "ftps") {
		c.Connection.TLS = true
	}
	p := u.Path
	if p == "" {
		p = "/"
	}
	return endpoint{remote: true, path: p, cfg: &c, pw: pw}, nil
}

func (ep endpoint) sameServer(o endpoint) bool {
	return ep.remote && o.remote &&
		ep.cfg.Connection.Host == o.cfg.Connection.Host &&
		ep.cfg.Connection.Port == o.cfg.Connection.Port &&
		ep.cfg.Connection.Username == o.cfg.Connection.Username
}

func (ep endpoint) String() string {
	if !ep.remote {
		return ep.local
	}
	return fmt.Sprintf("ftp://%s@%s:%d%s", ep.cfg.Connection.Username, ep.cfg.Connection.Host, ep.cfg.Connection.Port, ep.path)
}

// dispatchURLCommand handles cp, mv, and ls/rm when an argument is a URL.
// It reports false when the command is not URL-based so the caller can fall back.
func dispatchURLCommand(ctx context.Context, env *urlEnv, subcmd string, args []string, stdout io.Writer) (bool, error) {
	switch subcmd {
	case "cp", "mv":
		return true, env.copyOrMove(ctx, subcmd, args, stdout)
	case "ls", "rm":
		var pos []string
		dirMode := false
		for _, a := range args {
			if a == "-d" && subcmd == "rm" {
				dirMode = true
			} else if !strings.HasPrefix(a, "-") || isURL(a) {
				pos = append(pos, a)
			}
		}
		if len(pos) != 1 || !isURL(pos[0]) {
			return false, nil
		}
		ep, err := env.parse(pos[0])
		if err != nil {
			return true, err
		}
		if subcmd == "ls" {
			return true, env.list(ctx, ep, stdout)
		}
		if err := env.removeRemote(ctx, ep, dirMode); err != nil {
			return true, err
		}
		fmt.Fprintf(stdout, "removed %s\n", ep)
		return true, nil
	}
	return false, nil
}

func (e *urlEnv) list(ctx context.Context, ep endpoint, stdout io.Writer) error {
	coord, err := e.mk(ep.cfg, ep.pw)
	if err != nil {
		return err
	}
	cl, err := coord.Dial(ctx)
	if err != nil {
		return err
	}
	defer cl.Close()
	lines, err := cl.List(ctx, ep.path)
	if err != nil {
		return err
	}
	for _, l := range lines {
		fmt.Fprintln(stdout, l)
	}
	return nil
}

func (e *urlEnv) removeRemote(ctx context.Context, ep endpoint, dirMode bool) error {
	coord, err := e.mk(ep.cfg, ep.pw)
	if err != nil {
		return err
	}
	cl, err := coord.Dial(ctx)
	if err != nil {
		return err
	}
	defer cl.Close()
	if dirMode {
		return cl.RemoveDir(ep.path)
	}
	return cl.Remove(ep.path)
}

func (e *urlEnv) copyOrMove(ctx context.Context, verb string, args []string, stdout io.Writer) error {
	if len(args) != 2 {
		return fmt.Errorf("%w: usage: ftpfast %s <source> <dest>  (each a local path or ftp://[user[:pass]@]host[:port]/path)", errUsage, verb)
	}
	src, err := e.parse(args[0])
	if err != nil {
		return err
	}
	dst, err := e.parse(args[1])
	if err != nil {
		return err
	}
	if src.remote && (src.path == "/" || strings.HasSuffix(src.path, "/")) {
		return fmt.Errorf("%w: source %q is not a file", errUsage, args[0])
	}
	dstArg := args[1]
	// A destination ending in "/" (or an existing local directory) means "into that directory".
	if dst.remote {
		if strings.HasSuffix(dst.path, "/") {
			dst.path = path.Join(dst.path, baseName(src))
		}
	} else if isLocalDir(dstArg) {
		dst.local = filepath.Join(dstArg, baseName(src))
	}

	if verb == "mv" {
		if src.sameServer(dst) {
			coord, err := e.mk(src.cfg, src.pw)
			if err != nil {
				return err
			}
			cl, err := coord.Dial(ctx)
			if err != nil {
				return err
			}
			defer cl.Close()
			if err := cl.Rename(src.path, dst.path); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "moved %s -> %s\n", src, dst)
			return nil
		}
		if !src.remote && !dst.remote {
			if err := os.Rename(src.local, dst.local); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "moved %s -> %s\n", src, dst)
			return nil
		}
	}

	if err := e.transfer(ctx, src, dst, stdout); err != nil {
		return err
	}
	if verb == "mv" {
		// The source is only removed after the copy fully succeeded.
		if src.remote {
			if err := e.removeRemote(ctx, src, false); err != nil {
				return fmt.Errorf("copied but could not remove source: %w", err)
			}
		} else if err := os.Remove(src.local); err != nil {
			return fmt.Errorf("copied but could not remove source: %w", err)
		}
		fmt.Fprintf(stdout, "removed source %s\n", src)
	}
	return nil
}

func (e *urlEnv) transfer(ctx context.Context, src, dst endpoint, stdout io.Writer) error {
	switch {
	case !src.remote && !dst.remote:
		n, err := copyLocal(src.local, dst.local)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "copied %s -> %s (%d bytes)\n", src.local, dst.local, n)
	case !src.remote && dst.remote:
		return e.upload(ctx, src.local, dst, stdout)
	case src.remote && !dst.remote:
		return e.download(ctx, src, dst.local, stdout)
	default:
		tmp, err := os.MkdirTemp("", "ftpfast-cp-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		staged := filepath.Join(tmp, baseName(src))
		if err := e.download(ctx, src, staged, stdout); err != nil {
			return err
		}
		return e.upload(ctx, staged, dst, stdout)
	}
	return nil
}

func (e *urlEnv) upload(ctx context.Context, local string, dst endpoint, stdout io.Writer) error {
	coord, err := e.mk(dst.cfg, dst.pw)
	if err != nil {
		return err
	}
	res, err := coord.Upload(ctx, local, dst.path)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "uploaded %s -> %s (%d bytes, %d parts, %s)\n",
		res.LocalPath, dst, res.Bytes, res.Parts, res.Mode)
	return nil
}

func (e *urlEnv) download(ctx context.Context, src endpoint, local string, stdout io.Writer) error {
	coord, err := e.mk(src.cfg, src.pw)
	if err != nil {
		return err
	}
	res, err := coord.Download(ctx, src.path, local, false)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "downloaded %s -> %s (%d bytes, %d parts, %s)\n",
		src, res.LocalPath, res.Bytes, res.Parts, res.Mode)
	return nil
}

func baseName(ep endpoint) string {
	if ep.remote {
		return path.Base(ep.path)
	}
	return filepath.Base(ep.local)
}

func isLocalDir(p string) bool {
	if strings.HasSuffix(p, "/") || strings.HasSuffix(p, string(filepath.Separator)) {
		return true
	}
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func copyLocal(from, to string) (int64, error) {
	in, err := os.Open(from)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return n, err
}
