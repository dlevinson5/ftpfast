package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"sync"
)

const (
	argon2Version   = 0x13
	argon2TypeID    = 2 // Argon2id
	argon2SyncSlice = 4
)

type argonBlock [128]uint64

// DefaultHashPassword hashes password with SPEC.md §5 parameters (m=65536 KiB, t=3, p=4).
func DefaultHashPassword(password string) (string, error) {
	return HashPassword(password, 65536, 3, 4)
}

// HashPassword produces an Argon2id v=19 PHC hash string using a 16-byte cryptographic salt.
func HashPassword(password string, memoryKiB, timeCost, parallelism uint32) (string, error) {
	var salt [16]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	tag, err := Argon2idRaw([]byte(password), salt[:], nil, nil, timeCost, memoryKiB, parallelism, 32)
	if err != nil {
		return "", err
	}
	b64Salt := base64.RawStdEncoding.EncodeToString(salt[:])
	b64Tag := base64.RawStdEncoding.EncodeToString(tag)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2Version, memoryKiB, timeCost, parallelism, b64Salt, b64Tag), nil
}

// VerifyPassword parses an Argon2id PHC string and checks password in constant time.
func VerifyPassword(password, phcHash string) (bool, error) {
	parts := strings.Split(phcHash, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false, fmt.Errorf("invalid argon2id PHC format")
	}
	if parts[2] != "v=19" {
		return false, fmt.Errorf("unsupported argon2id version %q (want v=19)", parts[2])
	}

	var mem, timeCost, lanes uint32
	var gotM, gotT, gotP bool
	for kv := range strings.SplitSeq(parts[3], ",") {
		k, vStr, ok := strings.Cut(kv, "=")
		if !ok {
			return false, fmt.Errorf("invalid argon2id parameter %q", kv)
		}
		val, err := strconv.ParseUint(vStr, 10, 32)
		if err != nil {
			return false, fmt.Errorf("invalid argon2id parameter %q: %w", kv, err)
		}
		switch k {
		case "m":
			mem, gotM = uint32(val), true
		case "t":
			timeCost, gotT = uint32(val), true
		case "p":
			lanes, gotP = uint32(val), true
		default:
			return false, fmt.Errorf("unknown argon2id parameter %q", k)
		}
	}
	if !gotM || !gotT || !gotP {
		return false, fmt.Errorf("missing m, t, or p in argon2id PHC")
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < 8 {
		return false, fmt.Errorf("invalid argon2id salt")
	}
	wantTag, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(wantTag) < 4 {
		return false, fmt.Errorf("invalid argon2id tag")
	}

	gotTag, err := Argon2idRaw([]byte(password), salt, nil, nil, timeCost, mem, lanes, uint32(len(wantTag)))
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(gotTag, wantTag) == 1, nil
}

// Argon2idRaw computes the raw RFC 9106 Argon2id v1.3 tag.
func Argon2idRaw(password, salt, secret, ad []byte, timeCost, memoryKiB, parallelism, tagLen uint32) ([]byte, error) {
	if parallelism < 1 || parallelism > (1<<24)-1 {
		return nil, fmt.Errorf("argon2id: invalid parallelism %d", parallelism)
	}
	if timeCost < 1 {
		return nil, fmt.Errorf("argon2id: invalid time cost %d", timeCost)
	}
	if memoryKiB < 8*parallelism {
		return nil, fmt.Errorf("argon2id: memory %d KiB too small for parallelism %d", memoryKiB, parallelism)
	}
	if len(salt) < 8 {
		return nil, fmt.Errorf("argon2id: salt must be >= 8 bytes")
	}
	if tagLen < 4 {
		return nil, fmt.Errorf("argon2id: tagLen must be >= 4 bytes")
	}

	h0 := argon2H0(password, salt, secret, ad, timeCost, memoryKiB, parallelism, tagLen)

	segmentLen := memoryKiB / (argon2SyncSlice * parallelism)
	laneLen := segmentLen * argon2SyncSlice
	memBlocks := laneLen * parallelism

	mem := make([]argonBlock, memBlocks)
	var seed [72]byte
	copy(seed[:64], h0[:])
	for lane := range parallelism {
		for firstTwo := range uint32(2) {
			binary.LittleEndian.PutUint32(seed[64:68], firstTwo)
			binary.LittleEndian.PutUint32(seed[68:72], lane)
			raw := Blake2bLong(1024, seed[:])
			loadBlock(&mem[lane*laneLen+firstTwo], raw)
		}
	}

	for pass := range timeCost {
		for slice := range uint32(argon2SyncSlice) {
			if parallelism == 1 {
				processSegment(mem, pass, 0, slice, timeCost, parallelism, segmentLen, laneLen, memBlocks)
			} else {
				var wg sync.WaitGroup
				wg.Add(int(parallelism))
				for lane := range parallelism {
					l := lane
					go func() {
						defer wg.Done()
						processSegment(mem, pass, l, slice, timeCost, parallelism, segmentLen, laneLen, memBlocks)
					}()
				}
				wg.Wait()
			}
		}
	}

	finalBlock := mem[laneLen-1]
	for lane := uint32(1); lane < parallelism; lane++ {
		b := &mem[lane*laneLen+laneLen-1]
		for k := range 128 {
			finalBlock[k] ^= b[k]
		}
	}

	var finalBytes [1024]byte
	for k := range 128 {
		binary.LittleEndian.PutUint64(finalBytes[k*8:], finalBlock[k])
	}
	return Blake2bLong(int(tagLen), finalBytes[:]), nil
}

func argon2H0(password, salt, secret, ad []byte, timeCost, memoryKiB, parallelism, tagLen uint32) [64]byte {
	h, _ := NewBlake2b(64, nil)
	var b4 [4]byte
	put32 := func(v uint32) {
		binary.LittleEndian.PutUint32(b4[:], v)
		_, _ = h.Write(b4[:])
	}
	putBytes := func(s []byte) {
		put32(uint32(len(s)))
		if len(s) > 0 {
			_, _ = h.Write(s)
		}
	}
	put32(parallelism)
	put32(tagLen)
	put32(memoryKiB)
	put32(timeCost)
	put32(argon2Version)
	put32(argon2TypeID)
	putBytes(password)
	putBytes(salt)
	putBytes(secret)
	putBytes(ad)

	var out [64]byte
	copy(out[:], h.Sum(nil))
	return out
}

func loadBlock(dst *argonBlock, raw []byte) {
	for i := range 128 {
		dst[i] = binary.LittleEndian.Uint64(raw[i*8:])
	}
}

func processSegment(mem []argonBlock, pass, lane, slice, timeCost, parallelism, segmentLen, laneLen, memBlocks uint32) {
	dataIndependent := pass == 0 && slice < 2
	var inputBlock, addrBlock, zeroBlock argonBlock
	if dataIndependent {
		inputBlock[0] = uint64(pass)
		inputBlock[1] = uint64(lane)
		inputBlock[2] = uint64(slice)
		inputBlock[3] = uint64(memBlocks)
		inputBlock[4] = uint64(timeCost)
		inputBlock[5] = uint64(argon2TypeID)
	}

	startIdx := uint32(0)
	if pass == 0 && slice == 0 {
		startIdx = 2
		if dataIndependent {
			inputBlock[6] = 1
			nextAddresses(&addrBlock, &inputBlock, &zeroBlock)
		}
	}

	laneBase := lane * laneLen
	currOffset := laneBase + slice*segmentLen + startIdx
	var prevOffset uint32
	if slice == 0 && startIdx == 0 {
		prevOffset = laneBase + laneLen - 1
	} else {
		prevOffset = currOffset - 1
	}

	for idx := startIdx; idx < segmentLen; idx++ {
		var pseudoRand uint64
		if dataIndependent {
			if idx%128 == 0 && !(slice == 0 && idx == 2) {
				inputBlock[6]++
				nextAddresses(&addrBlock, &inputBlock, &zeroBlock)
			}
			pseudoRand = addrBlock[idx%128]
		} else {
			pseudoRand = mem[prevOffset][0]
		}

		refLane := uint32(pseudoRand>>32) % parallelism
		if pass == 0 && slice == 0 {
			refLane = lane
		}

		var refAreaSize uint32
		if pass == 0 {
			if slice == 0 {
				refAreaSize = idx - 1
			} else if refLane == lane {
				refAreaSize = slice*segmentLen + idx - 1
			} else if idx == 0 {
				refAreaSize = slice*segmentLen - 1
			} else {
				refAreaSize = slice * segmentLen
			}
		} else {
			if refLane == lane {
				refAreaSize = laneLen - segmentLen + idx - 1
			} else if idx == 0 {
				refAreaSize = laneLen - segmentLen - 1
			} else {
				refAreaSize = laneLen - segmentLen
			}
		}

		j1 := uint64(uint32(pseudoRand))
		relPos := uint64(refAreaSize) - 1 - ((uint64(refAreaSize) * ((j1 * j1) >> 32)) >> 32)
		startPos := uint32(0)
		if pass != 0 && slice != argon2SyncSlice-1 {
			startPos = (slice + 1) * segmentLen
		}
		refIdx := (startPos + uint32(relPos)) % laneLen
		refOffset := refLane*laneLen + refIdx

		argon2Compress(&mem[currOffset], &mem[prevOffset], &mem[refOffset], pass != 0)
		prevOffset = currOffset
		currOffset++
	}
}

func nextAddresses(addr, input, zero *argonBlock) {
	var tmp argonBlock
	argon2Compress(&tmp, zero, input, false)
	argon2Compress(addr, zero, &tmp, false)
}

func fBlaMka(x, y uint64) uint64 {
	m := uint64(uint32(x)) * uint64(uint32(y))
	return x + y + 2*m
}

func gb(v *[16]uint64, a, b, c, d int) {
	v[a] = fBlaMka(v[a], v[b])
	v[d] = bits.RotateLeft64(v[d]^v[a], -32)
	v[c] = fBlaMka(v[c], v[d])
	v[b] = bits.RotateLeft64(v[b]^v[c], -24)
	v[a] = fBlaMka(v[a], v[b])
	v[d] = bits.RotateLeft64(v[d]^v[a], -16)
	v[c] = fBlaMka(v[c], v[d])
	v[b] = bits.RotateLeft64(v[b]^v[c], -63)
}

func permuteP(v *[16]uint64) {
	gb(v, 0, 4, 8, 12)
	gb(v, 1, 5, 9, 13)
	gb(v, 2, 6, 10, 14)
	gb(v, 3, 7, 11, 15)
	gb(v, 0, 5, 10, 15)
	gb(v, 1, 6, 11, 12)
	gb(v, 2, 7, 8, 13)
	gb(v, 3, 4, 9, 14)
}

func argon2Compress(dst, x, y *argonBlock, xorDst bool) {
	var r, z argonBlock
	for i := range 128 {
		r[i] = x[i] ^ y[i]
		z[i] = r[i]
	}

	// Row-wise P over 8 rows of 16 uint64s (8 x 128-byte registers)
	for row := range 8 {
		var v [16]uint64
		base := row * 16
		copy(v[:], z[base:base+16])
		permuteP(&v)
		copy(z[base:base+16], v[:])
	}

	// Column-wise P over 8 columns of 16 uint64s (pairs of uint64s across rows)
	for col := range 8 {
		var v [16]uint64
		for row := range 8 {
			idx := row*16 + col*2
			v[row*2] = z[idx]
			v[row*2+1] = z[idx+1]
		}
		permuteP(&v)
		for row := range 8 {
			idx := row*16 + col*2
			z[idx] = v[row*2]
			z[idx+1] = v[row*2+1]
		}
	}

	if xorDst {
		for i := range 128 {
			dst[i] ^= z[i] ^ r[i]
		}
	} else {
		for i := range 128 {
			dst[i] = z[i] ^ r[i]
		}
	}
}
