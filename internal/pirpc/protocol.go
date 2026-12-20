package pirpc

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// maxRPCFrameBytes bounds a single JSONL record so a buggy/malicious runtime
// cannot make the host accumulate an unbounded line. Real Pi records are
// usually well below a few hundred KiB; 8 MiB leaves comfortable headroom for
// large tool results and base64 image content.
const maxRPCFrameBytes = 8 * 1024 * 1024

var errRPCFrameTooLarge = errors.New("pi rpc protocol error: JSONL frame exceeds size limit")

// readBoundedLine reads one LF-delimited record, tolerating CRLF and a final
// record without a trailing newline. It never buffers more than max bytes.
func readBoundedLine(reader *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		if len(line)+len(fragment) > max {
			return nil, errRPCFrameTooLarge
		}
		line = append(line, fragment...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if len(line) > 0 && err == io.EOF {
				return line, io.EOF
			}
			if len(line) > 0 {
				return line, err
			}
			return nil, err
		}
		return line, nil
	}
}

// trimFrameLine strips only the JSONL record terminator (LF plus optional CR)
// and surrounding JSON whitespace; it does not split on Unicode separators.
func trimFrameLine(raw []byte) []byte {
	line := bytes.TrimSuffix(raw, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	return bytes.TrimSpace(line)
}

type promptDisposition struct {
	Disposition string `json:"disposition"`
}

// isHandledDisposition reports whether a successful prompt response was
// handled synchronously by Pi (for example a slash command), meaning no agent
// run will follow.
func isHandledDisposition(data json.RawMessage) bool {
	var d promptDisposition
	return json.Unmarshal(data, &d) == nil && d.Disposition == "handled"
}
