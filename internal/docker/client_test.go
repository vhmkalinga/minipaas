package docker

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func frame(stream byte, s string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
	return append(h, s...)
}

func TestDemux(t *testing.T) {
	var in bytes.Buffer
	in.Write(frame(1, "hello\n"))
	in.Write(frame(2, "oops\n"))
	in.Write(frame(1, "")) // empty frames happen
	in.Write(frame(1, "bye\n"))
	var out bytes.Buffer
	if err := Demux(&in, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "hello\noops\nbye\n" {
		t.Fatalf("got %q", got)
	}
}
