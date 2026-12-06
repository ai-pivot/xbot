package plugin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// jsonLineWriter writes JSON objects as newline-delimited lines.
type jsonLineWriter struct {
	w io.Writer
}

func (j *jsonLineWriter) write(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = j.w.Write(data)
	return err
}

// jsonLineReader reads newline-delimited JSON objects.
//
// Deliberately NOT bufio.Scanner: Scanner enforces a maximum token size and
// aborts with "bufio.Scanner: token too long" once a single line exceeds it.
// Plugin responses are arbitrary — a big git diff legitimately produces a
// multi-megabyte line — and that abort killed the plugin's stdout, surfacing to
// users as a hard "plugin stdout closed" crash. bufio.Reader has no line limit.
type jsonLineReader struct {
	r *bufio.Reader
}

func newJSONLineReader(r io.Reader) *jsonLineReader {
	return &jsonLineReader{r: bufio.NewReader(r)}
}

// maxJSONLineBytes caps a single JSON line read from a plugin process (16MB)
// to allow large responses (e.g. git diffs) while preventing OOM from a
// runaway/malicious plugin emitting an unbounded line without newlines.
const maxJSONLineBytes = 16 * 1024 * 1024

// readLine reads a single raw JSON line from stdout, enforcing maxJSONLineBytes.
// The returned slice is freshly allocated, so it is safe to retain.
func (j *jsonLineReader) readLine() ([]byte, error) {
	line, err := readBoundedLine(j.r, maxJSONLineBytes)
	if err != nil && len(line) == 0 {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("plugin process exited (EOF)")
		}
		return nil, fmt.Errorf("read from plugin: %w", err)
	}
	line = bytes.TrimRight(line, "\r\n")
	if len(line) == 0 {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("plugin process exited (EOF)")
		}
		return nil, fmt.Errorf("empty line from plugin")
	}
	return line, nil
}

// readBoundedLine reads until '\n' or EOF, failing if the line exceeds maxBytes.
func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(buf)+len(frag) > maxBytes {
			// Drain remainder of oversized line so subsequent reads stay aligned
			// if the caller keeps reading, or fail cleanly on EOF/error.
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = r.ReadSlice('\n')
			}
			return nil, fmt.Errorf("line exceeds maximum size (%d bytes)", maxBytes)
		}
		buf = append(buf, frag...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return buf, err
	}
}

// WriteJSON marshals v as JSON followed by a newline and writes it to w.
func WriteJSON(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = w.Write(data)
	return err
}

// ReadJSON reads a single JSON line from the reader, enforcing maxJSONLineBytes.
func ReadJSON(r io.Reader, v any) error {
	line, err := readBoundedLine(bufio.NewReader(r), maxJSONLineBytes)
	if err != nil && len(line) == 0 {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("EOF")
		}
		return err
	}
	return json.Unmarshal(bytes.TrimRight(line, "\r\n"), v)
}

// FormatJSON formats a value as pretty-printed JSON.
func FormatJSON(v any) string {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("<error: %v>", err)
	}
	return string(data)
}
