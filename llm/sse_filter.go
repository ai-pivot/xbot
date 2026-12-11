// Package llm provides LLM client implementations.
//
// Importing this package registers a custom SSE decoder for
// "text/event-stream" content types. This is done via init() and
// affects the global ssestream decoder registry. Callers should be
// aware that importing llm modifies global SSE decoding behavior.
package llm

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"strings"

	"github.com/openai/openai-go/v3/packages/ssestream"
)

// init registers a filtered SSE decoder that skips comment lines (starting with ":")
// and empty data events. This reduces noise in SSE stream processing.
func init() {
	// 2026-12-02：可用 XBOT_DISABLE_SSE_FILTER=1 回退到 SDK 默认 decoder。
	// 排查 R3（sglext 在独立的尾事件里）时发现自定义 decoder 可能丢事件，
	// 保留开关以便二分定位。
	if strings.TrimSpace(os.Getenv("XBOT_DISABLE_SSE_FILTER")) == "1" {
		return
	}
	for _, contentType := range []string{
		"text/event-stream",
		"text/event-stream; charset=utf-8",
	} {
		ssestream.RegisterDecoder(contentType, func(rc io.ReadCloser) ssestream.Decoder {
			return &sseEventFilterDecoder{rc: rc, reader: bufio.NewReaderSize(rc, 64*1024)}
		})
	}
}

// sseEventFilterDecoder mirrors openai-go's eventStreamDecoder, but skips
// comment-only and empty-data SSE events before they reach JSON unmarshal.
// Uses bufio.Reader instead of bufio.Scanner so arbitrarily large lines
// (e.g. R3 routed_experts payloads exceeding 32MB) never fail with ErrTooLong.
type sseEventFilterDecoder struct {
	evt    ssestream.Event
	rc     io.ReadCloser
	reader *bufio.Reader
	err    error
	eof    bool
}

func (s *sseEventFilterDecoder) Next() bool {
	if s.err != nil || s.eof {
		return false
	}

	event := ""
	data := bytes.NewBuffer(nil)

	for {
		rawLine, err := s.reader.ReadBytes('\n')
		if len(rawLine) > 0 {
			txt := bytes.TrimRight(rawLine, "\r\n")

			// Blank line dispatches the current event. Per the SSE spec, events
			// with empty data are discarded instead of dispatched.
			if len(txt) == 0 {
				if len(bytes.TrimSpace(data.Bytes())) == 0 {
					event = ""
					data.Reset()
				} else {
					s.evt = ssestream.Event{
						Type: event,
						Data: data.Bytes(),
					}
					if err == io.EOF {
						s.eof = true
					} else if err != nil {
						s.err = err
					}
					return true
				}
			} else {
				name, value, _ := bytes.Cut(txt, []byte(":"))
				if len(value) > 0 && value[0] == ' ' {
					value = value[1:]
				}

				switch string(name) {
				case "":
					// ": keep-alive" style comment.
				case "event":
					event = string(value)
				case "data":
					if _, werr := data.Write(value); werr != nil {
						s.err = werr
						return false
					}
					if _, werr := data.WriteRune('\n'); werr != nil {
						s.err = werr
						return false
					}
				}
			}
		}

		if err != nil {
			if err == io.EOF {
				s.eof = true
				// Flush any pending event when stream ends without a trailing blank line.
				if len(bytes.TrimSpace(data.Bytes())) > 0 {
					s.evt = ssestream.Event{
						Type: event,
						Data: data.Bytes(),
					}
					return true
				}
				return false
			}
			s.err = err
			return false
		}
	}
}

func (s *sseEventFilterDecoder) Event() ssestream.Event {
	return s.evt
}

func (s *sseEventFilterDecoder) Close() error {
	return s.rc.Close()
}

func (s *sseEventFilterDecoder) Err() error {
	return s.err
}
