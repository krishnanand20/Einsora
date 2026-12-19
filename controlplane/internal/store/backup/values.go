package backup

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// A row is a JSON array of its values, in its table's column order, on one line. Each type has one
// form: null; a string (text, a UUID, a time in RFC 3339 UTC, a JSON value's compact text, or bytes
// in base64); a number (int); or true or false (bool). JSON values are held as text, so a NULL and
// a JSON null stay apart.

// appendValue appends v, as a Reader gives it for a column of type ty, to line.
func appendValue(line []byte, ty Type, v any) ([]byte, error) {
	if v == nil {
		return append(line, "null"...), nil
	}
	switch ty {
	case Text, UUID:
		s, ok := v.(string)
		if !ok {
			break
		}
		return appendString(line, s)
	case JSON:
		s, ok := v.(string)
		if !ok {
			break
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, []byte(s)); err != nil {
			return line, fmt.Errorf("holds JSON that doesn't parse: %w", err)
		}
		return appendString(line, compact.String())
	case Int:
		n, ok := v.(int64)
		if !ok {
			break
		}
		return strconv.AppendInt(line, n, 10), nil
	case Bool:
		b, ok := v.(bool)
		if !ok {
			break
		}
		return strconv.AppendBool(line, b), nil
	case Time:
		t, ok := v.(time.Time)
		if !ok {
			break
		}
		line = append(line, '"')
		line = t.UTC().AppendFormat(line, time.RFC3339Nano)
		return append(line, '"'), nil
	case Bytes:
		b, ok := v.([]byte)
		if !ok {
			break
		}
		line = append(line, '"')
		line = base64.StdEncoding.AppendEncode(line, b)
		return append(line, '"'), nil
	}
	return line, fmt.Errorf("holds a %T, not a %s", v, ty)
}

// appendString appends s as a JSON string. Text that isn't UTF-8 is refused rather than changed:
// JSON would replace it, and Postgres can't hold it.
func appendString(line []byte, s string) ([]byte, error) {
	if !utf8.ValidString(s) {
		return line, errors.New("holds text that isn't valid UTF-8")
	}
	b, err := json.Marshal(s)
	return append(line, b...), err
}

// decodeRow reads a row written by appendValue, checking each value against its column's type.
func decodeRow(line []byte, cols []Column) ([]any, error) {
	var raw []json.RawMessage
	if err := json.Unmarshal(line, &raw); err != nil {
		return nil, err
	}
	if len(raw) != len(cols) {
		return nil, fmt.Errorf("%d values for %d columns", len(raw), len(cols))
	}
	row := make([]any, len(raw))
	for i, r := range raw {
		v, err := decodeValue(r, cols[i].Type)
		if err != nil {
			return nil, fmt.Errorf("column %s: %w", cols[i].Name, err)
		}
		row[i] = v
	}
	return row, nil
}

func decodeValue(r json.RawMessage, ty Type) (any, error) {
	if string(r) == "null" {
		return nil, nil
	}
	switch ty {
	case Int:
		var n int64
		err := json.Unmarshal(r, &n)
		return n, err
	case Bool:
		var b bool
		err := json.Unmarshal(r, &b)
		return b, err
	case Bytes:
		var b []byte
		err := json.Unmarshal(r, &b)
		return b, err
	}
	var s string
	if err := json.Unmarshal(r, &s); err != nil {
		return nil, err
	}
	switch ty {
	case Text:
		return s, nil
	case UUID:
		if u, err := uuid.Parse(s); err != nil || u.String() != s {
			return nil, fmt.Errorf("%q isn't a UUID", s)
		}
		return s, nil
	case JSON:
		if !json.Valid([]byte(s)) {
			return nil, errors.New("holds JSON that doesn't parse")
		}
		return s, nil
	case Time:
		t, err := time.Parse(time.RFC3339Nano, s)
		return t.UTC(), err
	}
	return nil, fmt.Errorf("unknown type %q", ty)
}
