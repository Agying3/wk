package raccoon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// Stream checks every model echo before releasing its frame. The first
// frame is read eagerly so HTTP failures can still be returned as JSON.
type Stream struct {
	scanner *bufio.Scanner
	pending []byte
	native  string
	ended   bool
	Failure *Failure
	observe func([]byte)
}

func NewStream(r io.Reader, model string) (*Stream, error) {
	return NewStreamWithObserver(r, model, nil)
}

// NewStreamWithObserver observes each decoded frame before error redaction or
// model validation. It never observes scanner read-ahead beyond that frame.
// The observer must not retain payload or expose unverified response content.
func NewStreamWithObserver(r io.Reader, model string, observe func([]byte)) (*Stream, error) {
	s := &Stream{scanner: bufio.NewScanner(r), native: model, observe: observe}
	s.scanner.Buffer(make([]byte, 32<<10), 2<<20)
	s.next()
	if s.Failure != nil {
		return nil, s.Failure
	}
	if s.ended {
		return nil, Fail(502, "empty_upstream_response")
	}
	return s, nil
}
func (s *Stream) fail(e *Failure) {
	s.Failure = e
	s.ended = true
	raw, _ := json.Marshal(map[string]any{"error": map[string]string{"type": "upstream_error", "code": e.Code, "message": e.Code}})
	s.pending = append(append([]byte("data: "), raw...), '\n', '\n')
}
func (s *Stream) next() {
	var payload []byte
	for s.scanner.Scan() {
		line := s.scanner.Bytes()
		if len(line) == 0 {
			if len(payload) > 0 {
				break
			}
			continue
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		if len(payload) > 0 {
			payload = append(payload, '\n')
		}
		payload = append(payload, bytes.TrimSpace(line[5:])...)
		if len(payload) > 2<<20 {
			s.fail(Fail(502, "frame_too_large"))
			return
		}
	}
	if len(payload) == 0 || s.scanner.Err() != nil {
		s.fail(Fail(502, "incomplete_upstream_stream"))
		return
	}
	if string(payload) == "[DONE]" {
		s.pending = []byte("data: [DONE]\n\n")
		s.ended = true
		return
	}
	var obj map[string]any
	if json.Unmarshal(payload, &obj) != nil || obj == nil {
		s.fail(Fail(502, "invalid_upstream_stream"))
		return
	}
	if s.observe != nil {
		s.observe(payload)
	}
	if obj["error"] != nil || obj["code"] != nil && obj["code"] != float64(0) && obj["code"] != "0" && obj["code"] != float64(200) && obj["code"] != "200" {
		s.fail(Classify(200, payload, ""))
		return
	}
	m, ok := obj["model"].(string)
	if !ok || strings.TrimSpace(m) == "" {
		s.fail(Fail(502, "model_echo_missing"))
		return
	}
	if !strings.EqualFold(strings.TrimSpace(m), s.native) {
		s.fail(Fail(502, "model_echo_mismatch"))
		return
	}
	if obj["choices"] == nil && obj["usage"] == nil {
		s.fail(Fail(502, "invalid_upstream_stream"))
		return
	}
	obj["model"] = "raccoon/" + s.native
	raw, _ := json.Marshal(obj)
	s.pending = append(append([]byte("data: "), raw...), '\n', '\n')
}
func (s *Stream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(s.pending) == 0 {
		if s.ended {
			return 0, io.EOF
		}
		s.next()
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}
