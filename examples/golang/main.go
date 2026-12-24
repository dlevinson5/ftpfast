// Command upload-comparison uploads a large file to an ftpfast server twice,
// once as a plain single-stream FTP upload and once with ftpfast's multipart
// delivery, and compares the elapsed times.
//
// Configuration comes from environment variables (all optional):
//
//	FTPFAST_HOST         server host                 (default 127.0.0.1)
//	FTPFAST_PORT         server port                 (default 2121)
//	FTPFAST_USER         user name                   (default test)
//	FTPFAST_PASSWORD     password                    (default password)
//	FTPFAST_INSECURE     0 = verify the TLS certificate (default 1: the test
//	                     server uses a self-signed certificate)
//	FTPFAST_NO_TLS       1 = plain FTP, no TLS       (default 0)
//	FTPFAST_REMOTE_DIR   remote folder for the uploads       (default /uploads)
//	FTPFAST_FILE_MB      size of the test file in MB (default 500)
//	FTPFAST_PART_MIB     multipart part size in MiB  (default 16)
//	FTPFAST_CONCURRENCY  parallel part uploads       (default 16)
//
// Run it with:  go run .
package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/dlevinson5/ftpfast/clients/golang"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}

// makeTestFile writes sizeMB megabytes of random data (a 4 MiB random block
// repeated) to a temporary file and returns its path.
func makeTestFile(sizeMB int) (string, error) {
	f, err := os.CreateTemp("", "ftpfast-example-*.bin")
	if err != nil {
		return "", err
	}
	defer f.Close()
	block := make([]byte, 4<<20)
	if _, err := io.ReadFull(rand.Reader, block); err != nil {
		return "", err
	}
	remaining := int64(sizeMB) * 1_000_000
	for remaining > 0 {
		n := int64(len(block))
		if remaining < n {
			n = remaining
		}
		if _, err := f.Write(block[:n]); err != nil {
			return "", err
		}
		remaining -= n
	}
	return f.Name(), nil
}

// progressPrinter returns a progress callback that redraws one line at most four times a second.
func progressPrinter() ftpfast.ProgressFunc {
	var last time.Time
	return func(done, total int64) {
		if time.Since(last) < 250*time.Millisecond && done < total {
			return
		}
		last = time.Now()
		fmt.Printf("\r      %6.1f%%  %7.1f / %.1f MB", 100*float64(done)/float64(total), float64(done)/1e6, float64(total)/1e6)
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "\nerror:", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	cfg := ftpfast.DefaultConfig()
	cfg.Host = env("FTPFAST_HOST", "127.0.0.1")
	cfg.Port = envInt("FTPFAST_PORT", 2121)
	cfg.Username = env("FTPFAST_USER", "test")
	cfg.Password = env("FTPFAST_PASSWORD", "password")
	cfg.InsecureSkipVerify = os.Getenv("FTPFAST_INSECURE") != "0"
	cfg.TLS = os.Getenv("FTPFAST_NO_TLS") != "1"
	cfg.PartSizeMiB = int64(envInt("FTPFAST_PART_MIB", 16))
	cfg.UploadConcurrency = envInt("FTPFAST_CONCURRENCY", 16)
	sizeMB := envInt("FTPFAST_FILE_MB", 500)

	ff, err := ftpfast.New(cfg)
	if err != nil {
		return err
	}
	defer ff.Close()

	fmt.Printf("ftpfast upload comparison (Go SDK)\n")
	fmt.Printf("server : %s:%d (user %s, TLS %v)\n", cfg.Host, cfg.Port, cfg.Username, cfg.TLS)
	fmt.Printf("file   : %d MB of random data\n", sizeMB)

	if err := ff.Connect(ctx); err != nil {
		return fmt.Errorf("cannot connect: %w", err)
	}
	multipart, err := ff.SupportsMultipart(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("server supports multipart (X-MP): %v\n\n", multipart)

	local, err := makeTestFile(sizeMB)
	if err != nil {
		return err
	}
	defer os.Remove(local)

	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	remoteDir := strings.TrimRight(env("FTPFAST_REMOTE_DIR", "/uploads"), "/")
	remoteStream := remoteDir + "/ftpfast-example-" + stamp + "-stream.bin"
	remoteMulti := remoteDir + "/ftpfast-example-" + stamp + "-multipart.bin"
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = ff.Delete(cleanup, remoteStream)
		_ = ff.Delete(cleanup, remoteMulti)
	}()

	fmt.Println("[1/2] single-stream upload (plain STOR, one connection)")
	plain, err := ff.UploadFile(ctx, local, remoteStream, &ftpfast.TransferOptions{
		Multipart:  ftpfast.Bool(false),
		OnProgress: progressPrinter(),
	})
	if err != nil {
		return err
	}
	fmt.Printf("\n      done in %.1f s  (%.2f MB/s)\n\n", float64(plain.DurationMs)/1000, plain.ThroughputMBps)

	fmt.Printf("[2/2] multipart upload (%d MiB parts, up to %d parallel connections)\n", cfg.PartSizeMiB, cfg.UploadConcurrency)
	multi, err := ff.UploadFile(ctx, local, remoteMulti, &ftpfast.TransferOptions{OnProgress: progressPrinter()})
	if err != nil {
		return err
	}
	fmt.Printf("\n      done in %.1f s  (%.2f MB/s), mode=%s, %d parts\n\n", float64(multi.DurationMs)/1000, multi.ThroughputMBps, multi.Mode, multi.Parts)

	fmt.Println("---------------------------------------------------------------")
	fmt.Printf("single-stream : %8.1f s  %8.2f MB/s\n", float64(plain.DurationMs)/1000, plain.ThroughputMBps)
	fmt.Printf("multipart     : %8.1f s  %8.2f MB/s\n", float64(multi.DurationMs)/1000, multi.ThroughputMBps)
	if multi.Mode != ftpfast.ModeMultipart {
		fmt.Println("the server did not use multipart, so there is nothing to compare")
		return nil
	}
	saved := plain.DurationMs - multi.DurationMs
	switch {
	case multi.DurationMs > 0 && saved > 0:
		fmt.Printf("multipart was %.2fx faster: saved %.1f s (%.0f%% less time)\n",
			float64(plain.DurationMs)/float64(multi.DurationMs), float64(saved)/1000, 100*float64(saved)/float64(plain.DurationMs))
	default:
		fmt.Printf("multipart was not faster this time (%.1f s slower)\n", float64(-saved)/1000)
	}
	return nil
}
