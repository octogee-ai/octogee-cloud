package edgeroutes

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

var errExportSnapshotChanged = errors.New("authored export snapshot changed")

const maxExportSnapshotField = 64 << 10

type snapshotParser struct {
	br      *bufio.Reader
	digest  hash.Hash
	hashing bool
}

func (p *snapshotParser) take(b []byte) {
	if p.hashing {
		p.digest.Write(b)
	}
}

func (p *snapshotParser) expect(lit string) error {
	buf := make([]byte, len(lit))
	if _, err := io.ReadFull(p.br, buf); err != nil || string(buf) != lit {
		return errExportSnapshotChanged
	}
	p.take(buf)
	return nil
}

func (p *snapshotParser) jsonString() (string, error) {
	if b, err := p.br.ReadByte(); err != nil || b != '"' {
		return "", errExportSnapshotChanged
	}
	raw := []byte{'"'}
	for len(raw) < maxExportSnapshotField {
		b, err := p.br.ReadByte()
		if err != nil {
			return "", errExportSnapshotChanged
		}
		raw = append(raw, b)
		if b == '\\' {
			next, err := p.br.ReadByte()
			if err != nil {
				return "", errExportSnapshotChanged
			}
			raw = append(raw, next)
			continue
		}
		if b == '"' {
			p.take(raw)
			var s string
			if json.Unmarshal(raw, &s) != nil {
				return "", errExportSnapshotChanged
			}
			return s, nil
		}
	}
	return "", errExportSnapshotChanged
}

func (p *snapshotParser) size() (int, error) {
	var raw []byte
	for len(raw) <= 10 {
		next, err := p.br.Peek(1)
		if err != nil || next[0] < '0' || next[0] > '9' {
			break
		}
		b, _ := p.br.ReadByte()
		raw = append(raw, b)
	}
	n, err := strconv.Atoi(string(raw))
	if err != nil || n < 0 || strconv.Itoa(n) != string(raw) {
		return 0, errExportSnapshotChanged
	}
	p.take(raw)
	return n, nil
}

type snapshotContent struct {
	p    *snapshotParser
	done bool
}

func (c *snapshotContent) Read(b []byte) (int, error) {
	if c.done {
		return 0, io.EOF
	}
	if _, err := c.p.br.Peek(1); err != nil {
		return 0, errExportSnapshotChanged
	}
	chunk, _ := c.p.br.Peek(min(c.p.br.Buffered(), len(b)))
	if i := bytes.IndexByte(chunk, '"'); i >= 0 {
		chunk, c.done = chunk[:i], true
	}
	n := copy(b, chunk)
	c.p.take(chunk)
	_, _ = c.p.br.Discard(n)
	if n == 0 {
		return 0, io.EOF
	}
	return n, nil
}

func (p *snapshotParser) entry(staging string, index int) (exportFile, error) {
	f := exportFile{staged: filepath.Join(staging, strconv.Itoa(index))}
	if err := p.expect(exportEntryPrefix); err != nil {
		return f, err
	}
	out, err := os.OpenFile(f.staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return f, err
	}
	sum := sha256.New()
	content := base64.NewDecoder(base64.StdEncoding, &snapshotContent{p: p})
	n, err := io.Copy(io.MultiWriter(out, sum), io.LimitReader(content, maxAgentExportFileBytes+1))
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil || n > maxAgentExportFileBytes {
		return f, errExportSnapshotChanged
	}
	if err := p.expect(`","mode":`); err != nil {
		return f, err
	}
	if f.Mode, err = p.jsonString(); err != nil {
		return f, err
	}
	if err := p.expect(`,"path":`); err != nil {
		return f, err
	}
	if f.Path, err = p.jsonString(); err != nil {
		return f, err
	}
	if err := p.expect(`,"sha256":`); err != nil {
		return f, err
	}
	if f.SHA256, err = p.jsonString(); err != nil {
		return f, err
	}
	if err := p.expect(`,"size":`); err != nil {
		return f, err
	}
	if f.Size, err = p.size(); err != nil {
		return f, err
	}
	if err := p.expect("}"); err != nil {
		return f, err
	}
	if int64(f.Size) != n || f.SHA256 != hex.EncodeToString(sum.Sum(nil)) || f.Mode != "100644" && f.Mode != "100755" {
		return f, errExportSnapshotChanged
	}
	return f, nil
}

func readExportSnapshot(r io.Reader, staging string) (*exportCapture, error) {
	p := &snapshotParser{br: bufio.NewReaderSize(r, 64<<10), digest: sha256.New()}
	c := &exportCapture{staging: staging, files: []exportFile{}}
	if err := p.expect(`{"files":`); err != nil {
		return nil, err
	}
	p.hashing = true
	if err := p.expect("["); err != nil {
		return nil, err
	}
	var total int64
	for i := 0; ; i++ {
		next, err := p.br.Peek(1)
		if err != nil {
			return nil, errExportSnapshotChanged
		}
		if next[0] == ']' {
			break
		}
		if i > 0 {
			if err := p.expect(","); err != nil {
				return nil, err
			}
		}
		if i >= maxAgentExportFiles {
			return nil, errExportSnapshotChanged
		}
		f, err := p.entry(staging, i)
		if err != nil {
			return nil, err
		}
		total += int64(f.Size)
		if total > maxAgentExportTotalBytes {
			return nil, errExportSnapshotChanged
		}
		c.files = append(c.files, f)
	}
	if err := p.expect("]"); err != nil {
		return nil, err
	}
	p.hashing = false
	computed := hex.EncodeToString(p.digest.Sum(nil))
	var err error
	if err = p.expect(`,"digest":`); err != nil {
		return nil, err
	}
	if c.digest, err = p.jsonString(); err != nil {
		return nil, err
	}
	if err = p.expect(`,"assetIdentity":`); err != nil {
		return nil, err
	}
	if c.assetIdentity, err = p.jsonString(); err != nil {
		return nil, err
	}
	if err = p.expect("}"); err != nil {
		return nil, err
	}
	if _, err := p.br.ReadByte(); err != io.EOF || c.digest != computed {
		return nil, errExportSnapshotChanged
	}
	return c, nil
}
