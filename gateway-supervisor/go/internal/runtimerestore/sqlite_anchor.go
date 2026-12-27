package runtimerestore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
)

var sqliteMagicHeader = []byte("SQLite format 3\x00")

const maxSQLiteBTreeDepth = 32

func readSQLiteAnchorNative(file string) (*PostgresAnchor, bool, error) {
	for _, ext := range []string{"-wal", "-journal"} {
		if info, err := os.Stat(file + ext); err == nil && info.Size() > 0 {
			return nil, false, nil
		}
	}
	f, err := os.Open(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, true, nil
		}
		return nil, false, err
	}
	defer func() { _ = f.Close() }()

	var hdr [100]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return nil, false, nil
	}
	if !bytes.Equal(hdr[:16], sqliteMagicHeader) {
		return nil, false, nil
	}
	pageSize := int(binary.BigEndian.Uint16(hdr[16:18]))
	if pageSize == 1 {
		pageSize = 65536
	}
	if pageSize < 512 || pageSize > 65536 || (pageSize&(pageSize-1)) != 0 {
		return nil, false, nil
	}
	usableSize := pageSize - int(hdr[20])
	if usableSize < 480 {
		return nil, false, nil
	}
	textEncoding := binary.BigEndian.Uint32(hdr[56:60])
	if textEncoding != 1 {
		return nil, false, nil
	}

	reader := &sqlitePageReader{
		f:          f,
		pageSize:   pageSize,
		usableSize: usableSize,
		visited:    make(map[uint32]bool),
	}
	masterRows, ok := reader.scanTableBTree(1, 0)
	if !ok {
		return nil, false, nil
	}
	var rootPage uint32
	var createSQL string
	found := false
	for _, row := range masterRows {
		if len(row) < 5 {
			continue
		}
		typ, _ := row[0].(string)
		name, _ := row[1].(string)
		if typ == "table" && name == "openclaw_engine_anchor" {
			rp, okRP := row[3].(int64)
			sqlText, okSQL := row[4].(string)
			if !okRP || rp < 1 || rp > math.MaxUint32 || !okSQL {
				return nil, false, nil
			}
			rootPage = uint32(rp)
			createSQL = sqlText
			found = true
			break
		}
	}
	if !found {
		return nil, true, nil
	}
	storeIdx, engineIdx, schemaIdx, ok := parseAnchorColumnIndices(createSQL)
	if !ok {
		return nil, false, nil
	}

	reader.visited = make(map[uint32]bool)
	anchorRows, ok := reader.scanTableBTree(rootPage, 0)
	if !ok {
		return nil, false, nil
	}
	if len(anchorRows) != 1 {
		return nil, true, fmt.Errorf("Invalid PostgreSQL agent anchor: %s", file)
	}
	row := anchorRows[0]
	maxIdx := max(storeIdx, max(engineIdx, schemaIdx))
	if len(row) <= maxIdx {
		return nil, true, fmt.Errorf("Invalid PostgreSQL agent anchor: %s", file)
	}
	storeID, okStore := row[storeIdx].(string)
	engine, okEngine := row[engineIdx].(string)
	schema, okSchema := row[schemaIdx].(string)
	if !okStore || !okEngine || !okSchema || engine != "postgres" ||
		!storeIDShapeRe.MatchString(storeID) || !schemaShapeRe.MatchString(schema) {
		return nil, true, fmt.Errorf("Invalid PostgreSQL agent anchor: %s", file)
	}
	return &PostgresAnchor{StoreID: storeID, Schema: schema}, true, nil
}

type sqlitePageReader struct {
	f          *os.File
	pageSize   int
	usableSize int
	visited    map[uint32]bool
}

func (r *sqlitePageReader) readPage(pageNum uint32) ([]byte, bool) {
	if pageNum == 0 {
		return nil, false
	}
	buf := make([]byte, r.pageSize)
	offset := int64(pageNum-1) * int64(r.pageSize)
	if _, err := r.f.ReadAt(buf, offset); err != nil {
		return nil, false
	}
	return buf, true
}

func (r *sqlitePageReader) scanTableBTree(pageNum uint32, depth int) ([][]any, bool) {
	if depth > maxSQLiteBTreeDepth || r.visited[pageNum] {
		return nil, false
	}
	r.visited[pageNum] = true

	page, ok := r.readPage(pageNum)
	if !ok {
		return nil, false
	}
	hdrOff := 0
	if pageNum == 1 {
		hdrOff = 100
	}
	if hdrOff+8 > r.usableSize {
		return nil, false
	}
	pageType := page[hdrOff]
	cellCount := int(binary.BigEndian.Uint16(page[hdrOff+3 : hdrOff+5]))

	switch pageType {
	case 0x05:
		if hdrOff+12+cellCount*2 > r.usableSize {
			return nil, false
		}
		var out [][]any
		ptrBase := hdrOff + 12
		for i := 0; i < cellCount; i++ {
			cellOff := int(binary.BigEndian.Uint16(page[ptrBase+i*2 : ptrBase+i*2+2]))
			if cellOff+4 > r.usableSize {
				return nil, false
			}
			child := binary.BigEndian.Uint32(page[cellOff : cellOff+4])
			rows, ok := r.scanTableBTree(child, depth+1)
			if !ok {
				return nil, false
			}
			out = append(out, rows...)
		}
		rightMost := binary.BigEndian.Uint32(page[hdrOff+8 : hdrOff+12])
		rows, ok := r.scanTableBTree(rightMost, depth+1)
		if !ok {
			return nil, false
		}
		return append(out, rows...), true

	case 0x0d:
		if hdrOff+8+cellCount*2 > r.usableSize {
			return nil, false
		}
		maxLocal := uint64(r.usableSize - 35)
		ptrBase := hdrOff + 8
		out := make([][]any, 0, cellCount)
		for i := 0; i < cellCount; i++ {
			cellOff := int(binary.BigEndian.Uint16(page[ptrBase+i*2 : ptrBase+i*2+2]))
			if cellOff >= r.usableSize {
				return nil, false
			}
			payloadSize, n1, ok := readSQLiteVarint(page[cellOff:r.usableSize])
			if !ok || payloadSize > maxLocal {
				return nil, false
			}
			_, n2, ok := readSQLiteVarint(page[cellOff+n1 : r.usableSize])
			if !ok {
				return nil, false
			}
			payloadStart := cellOff + n1 + n2
			payloadEnd := payloadStart + int(payloadSize)
			if payloadEnd > r.usableSize {
				return nil, false
			}
			record, ok := decodeSQLiteRecord(page[payloadStart:payloadEnd])
			if !ok {
				return nil, false
			}
			out = append(out, record)
		}
		return out, true

	default:
		return nil, false
	}
}

func readSQLiteVarint(buf []byte) (uint64, int, bool) {
	if len(buf) == 0 {
		return 0, 0, false
	}
	var v uint64
	for i := 0; i < 8; i++ {
		if i >= len(buf) {
			return 0, 0, false
		}
		b := buf[i]
		v = (v << 7) | uint64(b&0x7f)
		if b&0x80 == 0 {
			return v, i + 1, true
		}
	}
	if len(buf) < 9 {
		return 0, 0, false
	}
	v = (v << 8) | uint64(buf[8])
	return v, 9, true
}

func decodeSQLiteRecord(payload []byte) ([]any, bool) {
	headerSize, n, ok := readSQLiteVarint(payload)
	if !ok || headerSize < uint64(n) || headerSize > uint64(len(payload)) {
		return nil, false
	}
	var serialTypes []uint64
	pos := n
	for uint64(pos) < headerSize {
		st, step, ok := readSQLiteVarint(payload[pos:headerSize])
		if !ok {
			return nil, false
		}
		serialTypes = append(serialTypes, st)
		pos += step
	}
	if uint64(pos) != headerSize {
		return nil, false
	}

	valPos := int(headerSize)
	values := make([]any, len(serialTypes))
	for i, st := range serialTypes {
		switch {
		case st == 0:
			values[i] = nil
		case st == 1:
			if valPos+1 > len(payload) {
				return nil, false
			}
			values[i] = int64(int8(payload[valPos]))
			valPos++
		case st == 2:
			if valPos+2 > len(payload) {
				return nil, false
			}
			values[i] = int64(int16(binary.BigEndian.Uint16(payload[valPos : valPos+2])))
			valPos += 2
		case st == 3:
			if valPos+3 > len(payload) {
				return nil, false
			}
			v := int64(payload[valPos])<<16 | int64(payload[valPos+1])<<8 | int64(payload[valPos+2])
			if v&(1<<23) != 0 {
				v -= 1 << 24
			}
			values[i] = v
			valPos += 3
		case st == 4:
			if valPos+4 > len(payload) {
				return nil, false
			}
			values[i] = int64(int32(binary.BigEndian.Uint32(payload[valPos : valPos+4])))
			valPos += 4
		case st == 5:
			if valPos+6 > len(payload) {
				return nil, false
			}
			var v int64
			for j := 0; j < 6; j++ {
				v = (v << 8) | int64(payload[valPos+j])
			}
			if v&(1<<47) != 0 {
				v -= 1 << 48
			}
			values[i] = v
			valPos += 6
		case st == 6:
			if valPos+8 > len(payload) {
				return nil, false
			}
			values[i] = int64(binary.BigEndian.Uint64(payload[valPos : valPos+8]))
			valPos += 8
		case st == 7:
			if valPos+8 > len(payload) {
				return nil, false
			}
			values[i] = math.Float64frombits(binary.BigEndian.Uint64(payload[valPos : valPos+8]))
			valPos += 8
		case st == 8:
			values[i] = int64(0)
		case st == 9:
			values[i] = int64(1)
		case st == 10 || st == 11:
			return nil, false
		case st >= 12 && st%2 == 0:
			size := int((st - 12) / 2)
			if valPos+size > len(payload) {
				return nil, false
			}
			cp := make([]byte, size)
			copy(cp, payload[valPos:valPos+size])
			values[i] = cp
			valPos += size
		default:
			size := int((st - 13) / 2)
			if valPos+size > len(payload) {
				return nil, false
			}
			values[i] = string(payload[valPos : valPos+size])
			valPos += size
		}
	}
	return values, true
}

func parseAnchorColumnIndices(createSQL string) (storeIdx, engineIdx, schemaIdx int, ok bool) {
	openIdx := strings.IndexByte(createSQL, '(')
	closeIdx := strings.LastIndexByte(createSQL, ')')
	if openIdx < 0 || closeIdx <= openIdx {
		return 0, 0, 0, false
	}
	body := createSQL[openIdx+1 : closeIdx]
	var parts []string
	depth := 0
	inSingle := false
	inDouble := false
	start := 0
	for i := 0; i < len(body); i++ {
		ch := body[i]
		switch {
		case inSingle:
			if ch == '\'' {
				inSingle = false
			}
		case inDouble:
			if ch == '"' {
				inDouble = false
			}
		case ch == '\'':
			inSingle = true
		case ch == '"':
			inDouble = true
		case ch == '(':
			depth++
		case ch == ')':
			depth--
		case ch == ',' && depth == 0:
			parts = append(parts, body[start:i])
			start = i + 1
		}
	}
	parts = append(parts, body[start:])

	storeIdx, engineIdx, schemaIdx = -1, -1, -1
	col := 0
	for _, rawPart := range parts {
		trimmed := strings.TrimSpace(rawPart)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		first := strings.Trim(fields[0], "\"`[]")
		upper := strings.ToUpper(first)
		switch upper {
		case "PRIMARY", "UNIQUE", "CHECK", "FOREIGN", "CONSTRAINT":
			continue
		}
		switch strings.ToLower(first) {
		case "store_id":
			storeIdx = col
		case "engine":
			engineIdx = col
		case "schema":
			schemaIdx = col
		}
		col++
	}
	if storeIdx < 0 || engineIdx < 0 || schemaIdx < 0 {
		return 0, 0, 0, false
	}
	return storeIdx, engineIdx, schemaIdx, true
}
