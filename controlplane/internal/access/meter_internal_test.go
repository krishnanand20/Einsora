package access

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestUsageIn(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		want *tokenUsage
	}{
		"a JSON response":     {`{"usage":{"prompt_tokens":12,"completion_tokens":5}}`, &tokenUsage{12, 5}},
		"no usage":            {`{"choices":[]}`, nil},
		"usage: null":         {`{"usage":null}`, nil},
		"an empty usage":      {`{"usage":{}}`, nil},
		"only a total":        {`{"usage":{"total_tokens":17}}`, nil},
		"one count missing":   {`{"usage":{"prompt_tokens":12}}`, nil},
		"a negative count":    {`{"usage":{"prompt_tokens":-1,"completion_tokens":5}}`, nil},
		"an impossible count": {`{"usage":{"prompt_tokens":9223372036854775807,"completion_tokens":1}}`, nil},
		"just over the bound": {`{"usage":{"prompt_tokens":16777217,"completion_tokens":1}}`, nil},
		"at the bound":        {`{"usage":{"prompt_tokens":16777216,"completion_tokens":0}}`, &tokenUsage{1 << 24, 0}},
		"not JSON":            {`usage`, nil},
		"a fractional count":  {`{"usage":{"prompt_tokens":1.5,"completion_tokens":1}}`, nil},
	} {
		got := usageIn([]byte(c.body))
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%s: usageIn = %+v, want %+v", name, got, c.want)
		}
	}
}

// chunks reads its pieces one per Read, then ends with err (io.EOF for a whole body).
type chunks struct {
	pieces []string
	err    error
	closed bool
}

func (c *chunks) Read(p []byte) (int, error) {
	if len(c.pieces) == 0 {
		return 0, c.err
	}
	n := copy(p, c.pieces[0])
	if n < len(c.pieces[0]) {
		c.pieces[0] = c.pieces[0][n:]
	} else {
		c.pieces = c.pieces[1:]
	}
	return n, nil
}

func (c *chunks) Close() error { c.closed = true; return nil }

func metered(t *testing.T, contentType string, body *chunks, readAll bool) (*tokenUsage, ending, int) {
	t.Helper()
	resp := &http.Response{Header: http.Header{"Content-Type": {contentType}}, Body: body}
	var usage *tokenUsage
	how, calls := ending(-1), 0
	meter(resp, func(u *tokenUsage, e ending) { usage, how, calls = u, e, calls+1 })
	if readAll {
		_, _ = io.ReadAll(resp.Body)
	} else {
		_, _ = resp.Body.Read(make([]byte, 64))
	}
	_ = resp.Body.Close()
	_ = resp.Body.Close() // counted once, however often it's closed
	if !body.closed {
		t.Error("the model server's body wasn't closed")
	}
	return usage, how, calls
}

func TestMeteredBody(t *testing.T) {
	const sse = "text/event-stream"
	usage, how, calls := metered(t, "application/json", &chunks{pieces: []string{`{"usage":{"prompt_`, `tokens":3,"completion_tokens":4}}`}, err: io.EOF}, true)
	if calls != 1 || how != endedWhole || usage == nil || *usage != (tokenUsage{3, 4}) {
		t.Errorf("a JSON response split across reads = %+v, %v, %d calls", usage, how, calls)
	}
	usage, how, _ = metered(t, sse, &chunks{pieces: []string{"data: {\"choices\":[]}\r\n\r\ndata:{\"usage\":{\"prompt_tokens\":7,", "\"completion_tokens\":3}}\r\n\r\n", "data: [DONE]\n\n"}, err: io.EOF}, true)
	if how != endedWhole || usage == nil || *usage != (tokenUsage{7, 3}) {
		t.Errorf("a stream with CRLF, no space after data:, and a usage line split across reads = %+v, %v", usage, how)
	}
	usage, _, _ = metered(t, sse, &chunks{pieces: []string{"data: {\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2}}\n", "data: {\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":6}}"}, err: io.EOF}, true)
	if usage == nil || *usage != (tokenUsage{5, 6}) {
		t.Errorf("the last usage, on a last line without a newline = %+v", usage)
	}
	_, how, _ = metered(t, "application/json", &chunks{pieces: []string{`{"choi`}, err: errors.New("the model server went away")}, true)
	if how != endedBroken {
		t.Errorf("a body that broke off = %v, want broken", how)
	}
	usage, how, _ = metered(t, "application/json", &chunks{pieces: []string{`{"choices":[]`, `,"usage":{"prompt_tokens":1,"completion_tokens":1}}`}, err: io.EOF}, false)
	if how != endedEarly || usage != nil {
		t.Errorf("a body closed before its end = %+v, %v, want early and unreported", usage, how)
	}
	big := `{"pad":"` + strings.Repeat("x", maxMetered) + `","usage":{"prompt_tokens":1,"completion_tokens":1}}`
	if usage, _, _ := metered(t, "application/json", &chunks{pieces: []string{big}, err: io.EOF}, true); usage != nil {
		t.Errorf("a JSON response over the bound = %+v, want unreported", usage)
	}
}
