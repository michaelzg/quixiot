package wire

import (
	"fmt"
	"io"

	"github.com/quic-go/quic-go/quicvarint"
)

type Kind uint8

const (
	KindPub Kind = 1 + iota
	KindSub
	KindUnsub
	KindPubAck
	KindErr
)

type Frame struct {
	Kind    Kind
	Topic   string
	Payload []byte
}

func Encode(frame Frame) ([]byte, error) {
	return AppendEncode(nil, frame)
}

// EncodedLen is the size of frame's encoding as produced by Encode.
func EncodedLen(frame Frame) int {
	return 1 + quicvarint.Len(uint64(len(frame.Topic))) + len(frame.Topic) + len(frame.Payload)
}

// AppendEncode appends frame's encoding to dst.
func AppendEncode(dst []byte, frame Frame) ([]byte, error) {
	if frame.Kind == 0 {
		return dst, fmt.Errorf("wire: frame kind is required")
	}
	if frame.Topic == "" {
		return dst, fmt.Errorf("wire: frame topic is required")
	}
	if dst == nil {
		dst = make([]byte, 0, EncodedLen(frame))
	}
	dst = append(dst, byte(frame.Kind))
	dst = quicvarint.Append(dst, uint64(len(frame.Topic)))
	dst = append(dst, frame.Topic...)
	dst = append(dst, frame.Payload...)
	return dst, nil
}

func Decode(data []byte) (Frame, error) {
	if len(data) < 2 {
		return Frame{}, fmt.Errorf("wire: short frame")
	}
	kind := Kind(data[0])
	if kind == 0 {
		return Frame{}, fmt.Errorf("wire: invalid kind 0")
	}
	topicLen, n, err := quicvarint.Parse(data[1:])
	if err != nil {
		return Frame{}, fmt.Errorf("wire: parse topic length: %w", err)
	}
	start := 1 + n
	end := start + int(topicLen)
	if end > len(data) {
		return Frame{}, fmt.Errorf("wire: topic length exceeds frame size")
	}
	topic := string(data[start:end])
	if topic == "" {
		return Frame{}, fmt.Errorf("wire: frame topic is required")
	}
	payload := make([]byte, len(data[end:]))
	copy(payload, data[end:])
	return Frame{
		Kind:    kind,
		Topic:   topic,
		Payload: payload,
	}, nil
}

// WriteStreamFrame writes a length-prefixed frame with a single Write call,
// so a QUIC stream sees one write (and one allocation) per frame instead of
// a separate header write.
func WriteStreamFrame(w io.Writer, frame Frame) error {
	if frame.Kind == 0 {
		return fmt.Errorf("wire: frame kind is required")
	}
	if frame.Topic == "" {
		return fmt.Errorf("wire: frame topic is required")
	}
	size := EncodedLen(frame)
	buf := make([]byte, 0, quicvarint.Len(uint64(size))+size)
	buf = quicvarint.Append(buf, uint64(size))
	buf, err := AppendEncode(buf, frame)
	if err != nil {
		return err
	}
	if _, err := w.Write(buf); err != nil {
		return fmt.Errorf("wire: write frame: %w", err)
	}
	return nil
}

func ReadStreamFrame(r io.Reader) (Frame, error) {
	reader := quicvarint.NewReader(r)
	size, err := quicvarint.Read(reader)
	if err != nil {
		return Frame{}, err
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return Frame{}, fmt.Errorf("wire: read frame body: %w", err)
	}
	return Decode(data)
}
