package worktreed

import (
	"bufio"
	"encoding/json"
	"io"
)

// MCP messages on the Unix socket are one JSON value per newline.
type messageReader struct{ scanner *bufio.Scanner }

func newMessageReader(r io.Reader, limit int) *messageReader {
	s := bufio.NewScanner(r)
	s.Buffer(nil, limit+1) // Include the newline in the scanner's limit.
	return &messageReader{scanner: s}
}

func (r *messageReader) Decode(v *message) error {
	if !r.scanner.Scan() {
		if err := r.scanner.Err(); err != nil {
			return err
		}
		return io.EOF
	}
	return json.Unmarshal(r.scanner.Bytes(), v)
}
