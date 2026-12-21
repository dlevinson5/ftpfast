package auth_test

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"ftpfast/internal/auth"
)

func TestBlake2bRFC7693Vector(t *testing.T) {
	h, err := auth.NewBlake2b(64, nil)
	if err != nil {
		t.Fatalf("NewBlake2b failed: %v", err)
	}
	_, _ = h.Write([]byte("abc"))
	got := hex.EncodeToString(h.Sum(nil))
	want := "ba80a53f981c4d0d6a2797b69f12f6e94c212f14685ac4b74b12bb6fdbffa2d17d87c5392aab792dc252d5de4533cc9518d38aa8dbf1925ab92386edd4009923"
	if got != want {
		t.Fatalf("BLAKE2b-512(\"abc\") =\n%s\nwant:\n%s", got, want)
	}

	// Empty string RFC 7693 vector
	hEmpty, err := auth.NewBlake2b(64, nil)
	if err != nil {
		t.Fatal(err)
	}
	gotEmpty := hex.EncodeToString(hEmpty.Sum(nil))
	wantEmpty := "786a02f742015903c6c6fd852552d272912f4740e15847618a86e217f71f5419d25e1031afee585313896444934eb04b903a685b1448b755d56f701afe9be2ce"
	if gotEmpty != wantEmpty {
		t.Fatalf("BLAKE2b-512(\"\") =\n%s\nwant:\n%s", gotEmpty, wantEmpty)
	}
}

func TestArgon2idRFC9106Vector(t *testing.T) {
	// RFC 9106 Section 5.3: Argon2id Test Vector
	// Iterations = 3, Memory = 32 KiB, Parallelism = 4, Tag length = 32
	password := bytes.Repeat([]byte{0x01}, 32)
	salt := bytes.Repeat([]byte{0x02}, 16)
	secret := bytes.Repeat([]byte{0x03}, 8)
	ad := bytes.Repeat([]byte{0x04}, 12)

	tag, err := auth.Argon2idRaw(password, salt, secret, ad, 3, 32, 4, 32)
	if err != nil {
		t.Fatalf("Argon2idRaw failed: %v", err)
	}
	got := hex.EncodeToString(tag)
	want := "0d640df58d78766c08c037a34a8b53c9d01ef0452d75b65eb52520e96b01e659"
	if got != want {
		t.Fatalf("Argon2id RFC 9106 §5.3 =\n%s\nwant:\n%s", got, want)
	}
}

func TestArgon2idPHCRoundTripAndRejections(t *testing.T) {
	phc, err := auth.HashPassword("s3cr3t!", 4096, 2, 2)
	if err != nil {
		t.Fatalf("HashPassword failed: %v", err)
	}
	if !strings.HasPrefix(phc, "$argon2id$v=19$m=4096,t=2,p=2$") {
		t.Fatalf("unexpected PHC format: %q", phc)
	}

	ok, err := auth.VerifyPassword("s3cr3t!", phc)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword valid = (%v, %v), want (true, nil)", ok, err)
	}

	ok, err = auth.VerifyPassword("wrong-pass", phc)
	if err != nil || ok {
		t.Fatalf("VerifyPassword wrong = (%v, %v), want (false, nil)", ok, err)
	}

	badHashes := []string{
		"",
		"not-a-phc",
		"$bcrypt$v=19$m=4096,t=2,p=2$c2FsdHNhbHQ$dGFndGFn",
		"$argon2id$v=18$m=4096,t=2,p=2$c2FsdHNhbHQ$dGFndGFn",
		"$argon2id$v=19$m=4,t=2,p=2$c2FsdHNhbHQ$dGFndGFn",
		"$argon2id$v=19$m=4096,t=2,p=2$@@@badbase64@@@$dGFndGFn",
	}
	for _, bh := range badHashes {
		ok, err := auth.VerifyPassword("s3cr3t!", bh)
		if err == nil || ok {
			t.Fatalf("VerifyPassword(%q) = (%v, %v), expected error", bh, ok, err)
		}
	}
}
