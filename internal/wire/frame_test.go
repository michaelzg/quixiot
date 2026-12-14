package wire

import (
	"bytes"
	"io"
	"reflect"
	"testing"

	"github.com/quic-go/quic-go/quicvarint"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	frame := Frame{
		Kind:    KindPub,
		Topic:   "clients/demo/telemetry",
		Payload: []byte("hello"),
	}

	encoded, err := Encode(frame)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	decoded, err := Decode(encoded)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !reflect.DeepEqual(decoded, frame) {
		t.Fatalf("round-trip mismatch: want %+v got %+v", frame, decoded)
	}
}

func TestWriteReadStreamFrame(t *testing.T) {
	frame := Frame{
		Kind:    KindSub,
		Topic:   "commands",
		Payload: []byte("payload"),
	}

	var buf bytes.Buffer
	if err := WriteStreamFrame(&buf, frame); err != nil {
		t.Fatalf("WriteStreamFrame: %v", err)
	}
	got, err := ReadStreamFrame(&buf)
	if err != nil {
		t.Fatalf("ReadStreamFrame: %v", err)
	}
	if !reflect.DeepEqual(got, frame) {
		t.Fatalf("stream frame mismatch: want %+v got %+v", frame, got)
	}
}

func TestReadStreamFrameEOF(t *testing.T) {
	if _, err := ReadStreamFrame(bytes.NewReader(nil)); err != io.EOF {
		t.Fatalf("ReadStreamFrame: want EOF got %v", err)
	}
}

func TestReadVarintMatchesQuicvarint(t *testing.T) {
	for _, v := range []uint64{0, 1, 63, 64, 16383, 16384, 1<<30 - 1, 1 << 30, 1<<62 - 1} {
		enc := quicvarint.Append(nil, v)
		got, err := readVarint(bytes.NewReader(enc))
		if err != nil || got != v {
			t.Fatalf("readVarint(%d): got %d err %v", v, got, err)
		}
	}
	if _, err := readVarint(bytes.NewReader(nil)); err != io.EOF {
		t.Fatalf("empty: want io.EOF got %v", err)
	}
	if _, err := readVarint(bytes.NewReader([]byte{0x80, 0x01})); err != io.ErrUnexpectedEOF {
		t.Fatalf("truncated: want io.ErrUnexpectedEOF got %v", err)
	}
}

func TestDecodeOwnedAliasesPayload(t *testing.T) {
	data, err := Encode(Frame{Kind: KindPub, Topic: "t", Payload: []byte("abc")})
	if err != nil {
		t.Fatal(err)
	}
	frame, err := DecodeOwned(data)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] = 'z'
	if string(frame.Payload) != "abz" {
		t.Fatalf("DecodeOwned should alias input, payload=%q", frame.Payload)
	}
	if cap(frame.Payload) != len(frame.Payload) {
		t.Fatalf("payload cap should be clipped: len=%d cap=%d", len(frame.Payload), cap(frame.Payload))
	}
}
