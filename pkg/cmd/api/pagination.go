package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/cli/cli/v2/pkg/jsoncolor"
)

var linkRE = regexp.MustCompile(`<([^>]+)>;\s*rel="([^"]+)"`)

func findNextPage(resp *http.Response) (string, bool) {
	for _, m := range linkRE.FindAllStringSubmatch(resp.Header.Get("Link"), -1) {
		if len(m) > 2 && m[2] == "next" {
			return m[1], true
		}
	}
	return "", false
}

func findEndCursor(r io.Reader) string {
	dec := json.NewDecoder(r)

	var idx int
	var stack []json.Delim
	var lastKey string
	var contextKey string

	var endCursor string
	var hasNextPage bool
	var foundEndCursor bool
	var foundNextPage bool

loop:
	for {
		t, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return ""
		}

		switch tt := t.(type) {
		case json.Delim:
			switch tt {
			case '{', '[':
				stack = append(stack, tt)
				contextKey = lastKey
				idx = 0
			case '}', ']':
				stack = stack[:len(stack)-1]
				contextKey = ""
				idx = 0
			}
		default:
			isKey := len(stack) > 0 && stack[len(stack)-1] == '{' && idx%2 == 0
			idx++

			switch tt := t.(type) {
			case string:
				if isKey {
					lastKey = tt
				} else if contextKey == "pageInfo" && lastKey == "endCursor" {
					endCursor = tt
					foundEndCursor = true
					if foundNextPage {
						break loop
					}
				}
			case bool:
				if contextKey == "pageInfo" && lastKey == "hasNextPage" {
					hasNextPage = tt
					foundNextPage = true
					if foundEndCursor {
						break loop
					}
				}
			}
		}
	}

	if hasNextPage {
		return endCursor
	}
	return ""
}

func addPerPage(p string, perPage int, params map[string]any) string {
	if _, hasPerPage := params["per_page"]; hasPerPage {
		return p
	}

	idx := strings.IndexRune(p, '?')
	sep := "?"

	if idx >= 0 {
		if qp, err := url.ParseQuery(p[idx+1:]); err == nil && qp.Get("per_page") != "" {
			return p
		}
		sep = "&"
	}

	return fmt.Sprintf("%s%sper_page=%d", p, sep, perPage)
}

// paginatedArrayReader wraps a Reader to omit the opening and/or the closing square bracket of a
// JSON array in order to apply pagination context between multiple API requests.
type paginatedArrayReader struct {
	io.Reader
	isFirstPage bool
	isLastPage  bool

	hasEmittedValue *bool

	// State for the current page
	pending     []byte
	out         []byte
	err         error
	pageStarted bool
	pageDone    bool
	raw         bool
	inString    bool
	escaped     bool
	depth       int
}

func isJSONWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func (r *paginatedArrayReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	for len(r.out) == 0 {
		if r.err != nil {
			return 0, r.err
		}

		buf := make([]byte, 4096)
		n, err := r.Reader.Read(buf)
		if n > 0 {
			r.consume(buf[:n])
		}
		r.err = err
	}

	n := copy(p, r.out)
	r.out = r.out[n:]
	if len(r.out) == 0 && r.err != nil {
		return n, r.err
	}
	return n, nil
}

// consume transforms the bytes of the current page as they arrive. It tracks
// string state and bracket depth so that only the structural brackets of the
// page's outer array are rewritten, regardless of read sizes.
func (r *paginatedArrayReader) consume(data []byte) {
	r.pending = append(r.pending, data...)

	if r.hasEmittedValue == nil {
		r.hasEmittedValue = new(bool)
	}

	if !r.pageStarted {
		// Find the first non-whitespace byte of the page
		i := 0
		for i < len(r.pending) && isJSONWhitespace(r.pending[i]) {
			i++
		}
		if i == len(r.pending) {
			// Wait for more input
			return
		}

		if r.pending[i] != '[' {
			// Not a JSON array; pass the page through unchanged
			r.out = append(r.out, r.pending...)
			r.pending = r.pending[:0]
			r.pageStarted = true
			r.raw = true
			return
		}

		if r.isFirstPage {
			// Keep the opening bracket of the first page
			r.out = append(r.out, r.pending[:i+1]...)
			r.pending = append(r.pending[:0], r.pending[i+1:]...)
			r.depth = 1
			r.pageStarted = true
		} else {
			// Inspect the first non-whitespace byte after the opening bracket to
			// detect an empty page, even when the reader returns one byte at a time
			j := i + 1
			for j < len(r.pending) && isJSONWhitespace(r.pending[j]) {
				j++
			}
			if j == len(r.pending) {
				// Wait for more input
				return
			}

			if r.pending[j] == ']' {
				// Empty page: omit both brackets, except that the closing bracket
				// of the last page closes the combined array
				r.out = append(r.out, ' ')
				if r.isLastPage {
					r.out = append(r.out, ']')
				}
				r.pending = append(r.pending[:0], r.pending[j+1:]...)
				r.pageStarted = true
				r.pageDone = true
			} else {
				if *r.hasEmittedValue {
					r.out = append(r.out, ',')
				}
				r.pending = append(r.pending[:0], r.pending[i+1:]...)
				r.depth = 1
				r.pageStarted = true
			}
		}
	}

	if r.raw {
		r.out = append(r.out, r.pending...)
		r.pending = r.pending[:0]
		return
	}

	for _, b := range r.pending {
		if r.pageDone {
			r.out = append(r.out, b)
			continue
		}

		if r.inString {
			r.out = append(r.out, b)
			if r.escaped {
				r.escaped = false
			} else if b == '\\' {
				r.escaped = true
			} else if b == '"' {
				r.inString = false
			}
			continue
		}

		switch b {
		case '"':
			r.out = append(r.out, b)
			r.inString = true
			if r.depth == 1 {
				*r.hasEmittedValue = true
			}

		case '[':
			r.out = append(r.out, b)
			if r.depth >= 1 {
				*r.hasEmittedValue = true
			}
			r.depth++

		case ']':
			if r.depth > 1 {
				r.out = append(r.out, b)
				r.depth--
			} else {
				// Closing bracket of the page's outer array: keep it only on the
				// last page so that the combined output stays a single array
				if r.depth == 1 {
					if r.isLastPage {
						r.out = append(r.out, b)
					}
					r.depth--
				}
				r.pageDone = true
			}

		default:
			r.out = append(r.out, b)
			if r.depth == 1 && !isJSONWhitespace(b) && b != ',' {
				*r.hasEmittedValue = true
			}
		}
	}
	r.pending = r.pending[:0]
}

// jsonArrayWriter wraps a Writer which writes multiple pages of both JSON arrays
// and objects. Call Close to write the end of the array.
type jsonArrayWriter struct {
	io.Writer
	started bool
	color   bool
}

func (w *jsonArrayWriter) Preface() []json.Delim {
	if w.started {
		return []json.Delim{'['}
	}
	return nil
}

// ReadFrom implements io.ReaderFrom to write more data than read,
// which otherwise results in an error from io.Copy().
func (w *jsonArrayWriter) ReadFrom(r io.Reader) (int64, error) {
	var written int64
	buf := make([]byte, 4069)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			n, err := w.Write(buf[:n])
			written += int64(n)

			if err != nil {
				return written, err
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return written, err
		}
	}

	return written, nil
}

func (w *jsonArrayWriter) Close() error {
	var delims string
	if w.started {
		delims = "]"
	} else {
		delims = "[]"
	}

	w.started = false
	if w.color {
		return jsoncolor.WriteDelims(w, delims, ttyIndent)
	}

	_, err := w.Writer.Write([]byte(delims))
	return err
}

func startPage(w io.Writer) error {
	if jaw, ok := w.(*jsonArrayWriter); ok {
		var delims string
		var indent bool

		if !jaw.started {
			delims = "["
			jaw.started = true
		} else {
			delims = ","
			indent = true
		}

		if jaw.color {
			if indent {
				_, err := jaw.Write([]byte(ttyIndent))
				if err != nil {
					return err
				}
			}

			return jsoncolor.WriteDelims(w, delims, ttyIndent)
		}

		_, err := jaw.Write([]byte(delims))
		if err != nil {
			return err
		}
	}

	return nil
}
