package create

import (
	"bytes"
	"io"
	"regexp"
)

func NewRegexpWriter(out io.Writer, re *regexp.Regexp, repl string) *RegexpWriter {
	return &RegexpWriter{out: out, re: *re, repl: repl}
}

type RegexpWriter struct {
	out  io.Writer
	re   regexp.Regexp
	repl string
	buf  []byte
}

func (s *RegexpWriter) Write(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}

	filtered := []byte{}
	repl := []byte(s.repl)
	lines := bytes.SplitAfter(data, []byte("\n"))

	if len(s.buf) > 0 {
		lines[0] = append(s.buf, lines[0]...)
	}

	var partial []byte
	for i, line := range lines {
		// The last element is a partial line unless the input ended in a newline.
		// Keep it until the next Write or Flush so the regexp sees whole lines.
		if i == len(lines)-1 && !bytes.HasSuffix(line, []byte("\n")) {
			partial = append([]byte(nil), line...)
		} else {
			f := s.re.ReplaceAll(line, repl)
			if len(f) > 0 {
				filtered = append(filtered, f...)
			}
		}
	}

	if len(filtered) != 0 {
		if _, err := s.out.Write(filtered); err != nil {
			return 0, err
		}
	}
	s.buf = partial

	return len(data), nil
}

func (s *RegexpWriter) Flush() (int, error) {
	buf := s.buf
	s.buf = nil
	if len(buf) > 0 {
		repl := []byte(s.repl)
		filtered := s.re.ReplaceAll(buf, repl)
		if len(filtered) > 0 {
			return s.out.Write(filtered)
		}
	}

	return 0, nil
}
