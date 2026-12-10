package server

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/yama-lei/sub2agent/internal/crypto"
)

// The transcript archive (dev-docs/spec.md §7.3): one file per transcript,
// a run of records len(4, big endian) || nonce || AES-GCM(DEK, lines),
// each bound to its file and plaintext offset by its AAD.

// maxArchiveRecord bounds one record, so a corrupt length cannot make a
// read allocate without limit.
const maxArchiveRecord = 64 << 20

// maxTranscriptBytes bounds one transcript the server archives or mounts.
const maxTranscriptBytes = 512 << 20

// errArchiveCorrupt is an archive record that does not open: tampered
// with, or moved from another file or offset.
var errArchiveCorrupt = errors.New("transcript archive record does not authenticate")

var projectKeyRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,255}$`)

func archiveAAD(name string, off int64) []byte {
	aad := make([]byte, 0, len(name)+9)
	aad = append(aad, name...)
	aad = append(aad, 0)
	return binary.BigEndian.AppendUint64(aad, uint64(off))
}

// readArchive decrypts the archive file at path. It returns the plaintext
// and the length of the file's whole records: a torn last record (the
// server stopped while writing it) is left out, and the next append
// overwrites it.
func readArchive(box *crypto.Box, path, name string) ([]byte, int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	var plain []byte
	var pos int64
	for int64(len(raw))-pos >= 4 {
		n := int64(binary.BigEndian.Uint32(raw[pos:]))
		if n > maxArchiveRecord {
			return nil, 0, errArchiveCorrupt
		}
		if int64(len(raw))-pos-4 < n {
			break // torn
		}
		rec, err := box.OpenWith(raw[pos+4:pos+4+n], archiveAAD(name, int64(len(plain))))
		if err != nil {
			return nil, 0, errArchiveCorrupt
		}
		plain = append(plain, rec...)
		pos += 4 + n
		if len(plain) > maxTranscriptBytes {
			return nil, 0, fmt.Errorf("transcript archive %s exceeds %d bytes", name, maxTranscriptBytes)
		}
	}
	return plain, pos, nil
}

// appendArchive writes data as records at encLen, the length of the
// file's whole records, where the plaintext is plainOff bytes long, and
// returns the new length.
func appendArchive(box *crypto.Box, path, name string, encLen, plainOff int64, data []byte) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return encLen, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return encLen, err
	}
	defer f.Close()
	var buf bytes.Buffer
	for len(data) > 0 {
		n := len(data)
		if n > 8<<20 {
			n = 8 << 20
		}
		sealed, err := box.SealWith(data[:n], archiveAAD(name, plainOff))
		if err != nil {
			return encLen, err
		}
		buf.Write(binary.BigEndian.AppendUint32(nil, uint32(len(sealed))))
		buf.Write(sealed)
		plainOff += int64(n)
		data = data[n:]
	}
	if _, err := f.WriteAt(buf.Bytes(), encLen); err != nil {
		return encLen, err
	}
	encLen += int64(buf.Len())
	if err := f.Truncate(encLen); err != nil {
		return encLen, err
	}
	return encLen, f.Sync()
}

// pathMap replaces JSON-escaped paths in transcript lines: each from path
// only where it ends a path element, longest first.
type pathMap [][2]string

func newPathMap(pairs ...[2]string) pathMap {
	var m pathMap
	for _, p := range pairs {
		if p[0] == "" || p[1] == "" || p[0] == p[1] {
			continue
		}
		m = append(m, [2]string{jsonEscape(p[0]), jsonEscape(p[1])})
	}
	for i := 1; i < len(m); i++ {
		for j := i; j > 0 && len(m[j][0]) > len(m[j-1][0]); j-- {
			m[j], m[j-1] = m[j-1], m[j]
		}
	}
	return m
}

// jsonEscape is s as it appears inside a JSON string, the way JavaScript's
// JSON.stringify writes it (no HTML escaping).
func jsonEscape(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	out := strings.TrimSuffix(b.String(), "\n")
	return out[1 : len(out)-1]
}

func (m pathMap) apply(s string) string {
	for _, p := range m {
		from, to := p[0], p[1]
		if !strings.Contains(s, from) {
			continue
		}
		var b strings.Builder
		for {
			i := strings.Index(s, from)
			if i < 0 {
				b.WriteString(s)
				break
			}
			end := i + len(from)
			b.WriteString(s[:i])
			if end == len(s) || s[end] == '"' || s[end] == '/' || s[end] == '\\' {
				b.WriteString(to)
			} else {
				b.WriteString(from)
			}
			s = s[end:]
		}
		s = b.String()
	}
	return s
}

// splitLines turns complete lines (data ending in "\n") into the Lines of
// a transcript_sync frame.
func splitLines(data []byte) []string {
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// completeLines returns the part of data up to and including its last
// "\n": a line still being written waits for the next pass.
func completeLines(data []byte) []byte {
	i := bytes.LastIndexByte(data, '\n')
	if i < 0 {
		return nil
	}
	return data[:i+1]
}

// validUTF8 keeps transcript bytes byte-identical through JSON frames,
// which carry only valid UTF-8.
func validUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "�")
}

// readFrom reads path from off to its end, at most max bytes.
func readFrom(path string, off, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(f, max))
}
