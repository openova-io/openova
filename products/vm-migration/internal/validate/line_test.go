package validate

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

type lineValue struct {
	Name string
	N    int
}

func TestLineRoundTrip(t *testing.T) {
	line, err := EncodeLine(lineValue{Name: "web-01", N: 3})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, LinePrefix) || strings.Contains(line, "\n") {
		t.Fatalf("line = %q, want one line that starts with %q", line, LinePrefix)
	}
	var got lineValue
	if err := DecodeLine([]byte("signing in\n"+line+"\nsigned out\n"), &got); err != nil {
		t.Fatal(err)
	}
	if got != (lineValue{Name: "web-01", N: 3}) {
		t.Fatalf("decoded %+v", got)
	}
}

func TestLineLastWins(t *testing.T) {
	first, _ := EncodeLine(lineValue{Name: "first"})
	last, _ := EncodeLine(lineValue{Name: "last"})
	var got lineValue
	if err := DecodeLine([]byte(first+"\n"+last+"\n"), &got); err != nil {
		t.Fatal(err)
	}
	if got.Name != "last" {
		t.Fatalf("decoded %q, want the last line", got.Name)
	}
}

// TestLineLongAnswer: an answer that does not compress makes a line longer
// than the 64 KiB a scanner reads by default, and it is still read.
func TestLineLongAnswer(t *testing.T) {
	var noise []byte
	for i := 0; len(noise) < 150<<10; i++ {
		sum := sha256.Sum256([]byte{byte(i), byte(i >> 8)})
		noise = append(noise, sum[:]...)
	}
	v := lineValue{Name: hex.EncodeToString(noise)}
	line, err := EncodeLine(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(line) <= 64<<10 {
		t.Fatalf("the line is %d bytes, want more than %d", len(line), 64<<10)
	}
	var got lineValue
	if err := DecodeLine([]byte(line), &got); err != nil {
		t.Fatal(err)
	}
	if got.Name != v.Name {
		t.Fatal("a long answer did not survive")
	}
}

func gz(t *testing.T, data string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(data)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return LinePrefix + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestLineBad(t *testing.T) {
	cases := map[string]struct {
		log  string
		want string
	}{
		"no line":     {log: "signing in\nRESULTX abc\n", want: ErrNoLine.Error()},
		"empty":       {log: "", want: ErrNoLine.Error()},
		"not base64":  {log: LinePrefix + "%%%\n", want: "not base64"},
		"not gzip":    {log: LinePrefix + base64.StdEncoding.EncodeToString([]byte("plain")) + "\n", want: "not gzip"},
		"not json":    {log: gz(t, "{broken") + "\n", want: "not the JSON expected"},
		"wrong shape": {log: gz(t, `{"Name":7}`) + "\n", want: "not the JSON expected"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var got lineValue
			err := DecodeLine([]byte(c.log), &got)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error = %v, want one that holds %q", err, c.want)
			}
		})
	}
	var got lineValue
	if err := DecodeLine(nil, &got); !errors.Is(err, ErrNoLine) {
		t.Fatalf("error = %v, want ErrNoLine", err)
	}
}

// TestLineLargestAnswer: an answer of 64 MiB once uncompressed is read; one
// byte more is refused.
func TestLineLargestAnswer(t *testing.T) {
	value := `{"Name":"x"}`
	largest := value + strings.Repeat(" ", 64<<20-len(value))
	var got lineValue
	if err := DecodeLine([]byte(gz(t, largest)+"\n"), &got); err != nil || got.Name != "x" {
		t.Fatalf("an answer of 64 MiB: %+v, %v; want it read", got, err)
	}
	err := DecodeLine([]byte(gz(t, largest+" ")+"\n"), &got)
	if want := "the answer is larger than 67108864 bytes"; err == nil || err.Error() != want {
		t.Fatalf("an answer of 64 MiB and one byte: %v; want %q", err, want)
	}
}
