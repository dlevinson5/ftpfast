package ftpfast

import (
	"errors"
	"fmt"
	"strings"
)

// categoryError is a sentinel error category. Every category matches
// [ErrFTPFast] via errors.Is, so callers can test broadly or narrowly.
type categoryError struct{ msg string }

func (e *categoryError) Error() string { return e.msg }

// Is reports true for the [ErrFTPFast] base category.
func (e *categoryError) Is(target error) bool { return target == ErrFTPFast }

// ErrFTPFast is the base category: every error returned by this package
// matches it with errors.Is.
var ErrFTPFast error = errors.New("ftpfast")

// Error categories. Use errors.Is to test for them.
var (
	// ErrConfig indicates an invalid [FTPFastConfig].
	ErrConfig error = &categoryError{"ftpfast: invalid configuration"}
	// ErrAuthentication indicates that USER/PASS was rejected by the server.
	ErrAuthentication error = &categoryError{"ftpfast: authentication failed"}
	// ErrTLS indicates AUTH TLS was rejected or the TLS handshake/verification failed.
	ErrTLS error = &categoryError{"ftpfast: TLS negotiation failed"}
	// ErrNotFound matches any ReplyError with code 550 (missing file, access denied).
	ErrNotFound error = &categoryError{"ftpfast: not found"}
	// ErrNoUpload indicates SITE MPABORT found no active multipart upload (450).
	ErrNoUpload error = &categoryError{"ftpfast: no active multipart upload for path"}
	// ErrUnsupported indicates a multipart-only operation against a server without X-MP.
	ErrUnsupported error = &categoryError{"ftpfast: server does not support multipart (X-MP)"}
	// ErrAborted indicates the caller cancelled the operation through its context.
	ErrAborted error = &categoryError{"ftpfast: operation aborted"}
)

// ReplyError is an unexpected FTP reply. A 550 reply also matches [ErrNotFound].
type ReplyError struct {
	// Code is the three digit FTP reply code.
	Code int
	// Message is the server's reply text.
	Message string
}

// Error implements the error interface.
func (e *ReplyError) Error() string { return fmt.Sprintf("ftp %d: %s", e.Code, e.Message) }

// Is matches [ErrFTPFast] and, for code 550, [ErrNotFound].
func (e *ReplyError) Is(target error) bool {
	return target == ErrFTPFast || (target == ErrNotFound && e.Code == 550)
}

func newReplyError(code int, msg string) *ReplyError {
	if len(msg) >= 4 && !strings.Contains(msg, "\n") {
		msg = msg[4:]
	}
	return &ReplyError{Code: code, Message: strings.TrimSpace(msg)}
}

// wrapErr wraps err in the given category, preserving the original error for errors.Is/As.
func wrapErr(category, err error) error {
	return fmt.Errorf("%w: %w", category, err)
}
