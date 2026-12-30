package validate

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// LinePrefix starts the line a source helper prints on its standard output to
// hand its answer to the controller: the answer is JSON, compressed with gzip
// and written in base64. The answer of many machines does not fit the
// termination log of the container, so it travels in the log of the pod.
const LinePrefix = "RESULT "

// maxAnswer is the most bytes an answer may take once uncompressed.
const maxAnswer = 64 << 20

// ErrNoLine is the error of a log that holds no answer line.
var ErrNoLine = errors.New("the log holds no " + strings.TrimSpace(LinePrefix) + " line")

// EncodeLine returns the answer line of v, without the end of line.
func EncodeLine(v any) (string, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	return LinePrefix + base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}

// DecodeLine reads into v the last answer line of a pod log.
func DecodeLine(log []byte, v any) error {
	last := ""
	sc := bufio.NewScanner(bytes.NewReader(log))
	sc.Buffer(make([]byte, 0, 64<<10), len(log)+1)
	for sc.Scan() {
		if line := sc.Text(); strings.HasPrefix(line, LinePrefix) {
			last = line
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("reading the log: %w", err)
	}
	if last == "" {
		return ErrNoLine
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(last, LinePrefix)))
	if err != nil {
		return fmt.Errorf("the answer line is not base64: %w", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("the answer line is not gzip: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(zr, maxAnswer+1))
	if err != nil {
		return fmt.Errorf("the answer line is not gzip: %w", err)
	}
	if len(data) > maxAnswer {
		return fmt.Errorf("the answer is larger than %d bytes", maxAnswer)
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("the answer is not the JSON expected: %w", err)
	}
	return nil
}
