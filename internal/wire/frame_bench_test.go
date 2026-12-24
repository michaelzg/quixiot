package wire

import (
	"bytes"
	"io"
	"testing"
)

var benchFrame = Frame{Kind: KindPub, Topic: "clients/device-0042/telemetry", Payload: bytes.Repeat([]byte("x"), 256)}

func BenchmarkEncode(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Encode(benchFrame); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecode(b *testing.B) {
	data, _ := Encode(benchFrame)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Decode(data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeOwned(b *testing.B) {
	data, _ := Encode(benchFrame)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := DecodeOwned(data); err != nil {
			b.Fatal(err)
		}
	}
}

// countingWriter records Write calls: on a QUIC stream each Write is a
// separate trip through the stream's send machinery.
type countingWriter struct{ writes int }

func (w *countingWriter) Write(p []byte) (int, error) { w.writes++; return len(p), nil }

func BenchmarkWriteStreamFrame(b *testing.B) {
	w := &countingWriter{}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := WriteStreamFrame(w, benchFrame); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(w.writes)/float64(b.N), "writes/op")
}

func BenchmarkReadStreamFrame(b *testing.B) {
	var buf bytes.Buffer
	_ = WriteStreamFrame(&buf, benchFrame)
	raw := buf.Bytes()
	r := bytes.NewReader(raw)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.Reset(raw)
		if _, err := ReadStreamFrame(r); err != nil && err != io.EOF {
			b.Fatal(err)
		}
	}
}
