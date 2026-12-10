package main

// A small bencode reader and writer: enough to read a .torrent's file list
// and info hash (cross-seed) and to write a new .torrent (create torrent).

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
)

var errBencode = errors.New("not a valid .torrent file")

// bdecode parses one value starting at b[i]; it returns the value and the
// index just after it. Dictionaries are map[string]any, lists []any,
// strings string, integers int64.
func bdecode(b []byte, i int, depth int) (any, int, error) {
	if i >= len(b) || depth > 64 {
		return nil, 0, errBencode
	}
	switch c := b[i]; {
	case c == 'i':
		end := bytes.IndexByte(b[i:], 'e')
		if end < 0 {
			return nil, 0, errBencode
		}
		n, err := strconv.ParseInt(string(b[i+1:i+end]), 10, 64)
		if err != nil {
			return nil, 0, errBencode
		}
		return n, i + end + 1, nil
	case c == 'l':
		var out []any
		i++
		for i < len(b) && b[i] != 'e' {
			v, next, err := bdecode(b, i, depth+1)
			if err != nil {
				return nil, 0, err
			}
			out = append(out, v)
			i = next
		}
		if i >= len(b) {
			return nil, 0, errBencode
		}
		return out, i + 1, nil
	case c == 'd':
		out := map[string]any{}
		i++
		for i < len(b) && b[i] != 'e' {
			k, next, err := bdecode(b, i, depth+1)
			if err != nil {
				return nil, 0, err
			}
			key, ok := k.(string)
			if !ok {
				return nil, 0, errBencode
			}
			v, next2, err := bdecode(b, next, depth+1)
			if err != nil {
				return nil, 0, err
			}
			out[key] = v
			i = next2
		}
		if i >= len(b) {
			return nil, 0, errBencode
		}
		return out, i + 1, nil
	case c >= '0' && c <= '9':
		colon := bytes.IndexByte(b[i:], ':')
		if colon < 0 {
			return nil, 0, errBencode
		}
		n, err := strconv.Atoi(string(b[i : i+colon]))
		start := i + colon + 1
		if err != nil || n < 0 || start > len(b) || n > len(b)-start {
			return nil, 0, errBencode
		}
		return string(b[start : start+n]), start + n, nil
	}
	return nil, 0, errBencode
}

// infoSpan finds the raw bytes of the top-level "info" dictionary, whose
// SHA-1 is the torrent's info hash.
func infoSpan(b []byte) ([]byte, error) {
	if len(b) == 0 || b[0] != 'd' {
		return nil, errBencode
	}
	i := 1
	for i < len(b) && b[i] != 'e' {
		k, next, err := bdecode(b, i, 1)
		if err != nil {
			return nil, err
		}
		_, after, err := bdecode(b, next, 1)
		if err != nil {
			return nil, err
		}
		if k == "info" {
			return b[next:after], nil
		}
		i = after
	}
	return nil, errBencode
}

type metaFile struct {
	Path   string // "Top dir/sub/file.mkv", or the name for a one-file torrent
	Length int64
}

type metaInfo struct {
	Hash  string
	Name  string
	Files []metaFile
	Size  int64
}

func parseTorrent(b []byte) (*metaInfo, error) {
	raw, err := infoSpan(b)
	if err != nil {
		return nil, err
	}
	v, _, err := bdecode(raw, 0, 0)
	if err != nil {
		return nil, err
	}
	info, ok := v.(map[string]any)
	if !ok {
		return nil, errBencode
	}
	sum := sha1.Sum(raw)
	m := &metaInfo{Hash: hex.EncodeToString(sum[:])}
	m.Name, _ = info["name"].(string)
	if n, ok := info["length"].(int64); ok {
		m.Files = []metaFile{{m.Name, n}}
		m.Size = n
		return m, nil
	}
	files, _ := info["files"].([]any)
	for _, f := range files {
		fm, _ := f.(map[string]any)
		n, _ := fm["length"].(int64)
		parts, _ := fm["path"].([]any)
		p := m.Name
		for _, x := range parts {
			s, _ := x.(string)
			p += "/" + s
		}
		m.Files = append(m.Files, metaFile{p, n})
		m.Size += n
	}
	if len(m.Files) == 0 {
		return nil, errBencode
	}
	return m, nil
}

// bencode writes a value (map[string]any, []any, string, []byte, int, int64).
func bencode(w *bytes.Buffer, v any) {
	switch x := v.(type) {
	case string:
		fmt.Fprintf(w, "%d:%s", len(x), x)
	case []byte:
		fmt.Fprintf(w, "%d:", len(x))
		w.Write(x)
	case int:
		fmt.Fprintf(w, "i%de", x)
	case int64:
		fmt.Fprintf(w, "i%de", x)
	case []any:
		w.WriteByte('l')
		for _, e := range x {
			bencode(w, e)
		}
		w.WriteByte('e')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys) // bencode keys are sorted as raw bytes
		w.WriteByte('d')
		for _, k := range keys {
			bencode(w, k)
			bencode(w, x[k])
		}
		w.WriteByte('e')
	}
}
