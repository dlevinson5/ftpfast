package multipart

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ErrPathEscape indicates a path traversal or symlink escape outside the user's home_dir root.
var ErrPathEscape = errors.New("path escapes user root")

const maxSymlinkHops = 32

// ResolveUserRoot computes and validates the filesystem jail root <rootDir>/<homeDir>.
func ResolveUserRoot(rootDir, homeDir string) (string, error) {
	if strings.TrimSpace(rootDir) == "" {
		return "", fmt.Errorf("empty storage root_dir")
	}
	for seg := range strings.SplitSeq(filepath.ToSlash(homeDir), "/") {
		if seg == ".." {
			return "", ErrPathEscape
		}
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", err
	}
	canonBase, err := evalExistingPath(absRoot, 0)
	if err != nil {
		return "", err
	}
	joined := filepath.Join(canonBase, filepath.FromSlash(homeDir))
	if !isWithinRoot(canonBase, joined) {
		return "", ErrPathEscape
	}
	resolvedRoot, err := evalExistingPath(joined, 0)
	if err != nil {
		return "", err
	}
	if !isWithinRoot(canonBase, resolvedRoot) {
		return "", ErrPathEscape
	}
	return resolvedRoot, nil
}

// ResolveUserPath normalizes virtual FTP path arg against cwd, denies ".." traversal above "/"
// and denies symlink escapes (including dangling symlinks) outside userRoot.
func ResolveUserPath(userRoot, cwd, arg string) (string, string, error) {
	if strings.ContainsRune(arg, '\x00') || strings.ContainsRune(cwd, '\x00') {
		return "", "", ErrPathEscape
	}
	canonRoot, err := evalExistingPath(userRoot, 0)
	if err != nil {
		return "", "", err
	}

	var stack []string
	if !strings.HasPrefix(arg, "/") {
		for seg := range strings.SplitSeq(cwd, "/") {
			if seg == "" || seg == "." {
				continue
			}
			if seg == ".." {
				if len(stack) == 0 {
					return "", "", ErrPathEscape
				}
				stack = stack[:len(stack)-1]
				continue
			}
			stack = append(stack, seg)
		}
	}

	for seg := range strings.SplitSeq(arg, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(stack) == 0 {
				return "", "", ErrPathEscape
			}
			stack = stack[:len(stack)-1]
			continue
		}
		stack = append(stack, seg)
	}

	virtualPath := "/" + strings.Join(stack, "/")
	relOS := filepath.FromSlash(strings.Join(stack, "/"))
	candidate := canonRoot
	if relOS != "" {
		candidate = filepath.Join(canonRoot, relOS)
	}
	if !isWithinRoot(canonRoot, candidate) {
		return "", "", ErrPathEscape
	}

	resolved, err := evalExistingPath(candidate, 0)
	if err != nil {
		return "", "", err
	}
	if !isWithinRoot(canonRoot, resolved) {
		return "", "", ErrPathEscape
	}
	return virtualPath, resolved, nil
}

func isWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// evalExistingPath resolves symlinks on existing ancestors AND dangling symlinks along p,
// then re-attaches remaining non-existent trailing path segments.
func evalExistingPath(p string, hops int) (string, error) {
	if hops > maxSymlinkHops {
		return "", ErrPathEscape
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	cur := abs
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for _, t := range slices.Backward(tail) {
				resolved = filepath.Join(resolved, t)
			}
			return resolved, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		// Check whether cur itself is a dangling symlink on disk!
		if fi, lerr := os.Lstat(cur); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			linkTarget, rerr := os.Readlink(cur)
			if rerr != nil {
				return "", rerr
			}
			if !filepath.IsAbs(linkTarget) {
				linkTarget = filepath.Join(filepath.Dir(cur), linkTarget)
			}
			for _, t := range slices.Backward(tail) {
				linkTarget = filepath.Join(linkTarget, t)
			}
			return evalExistingPath(linkTarget, hops+1)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
