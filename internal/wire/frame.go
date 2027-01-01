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
	frame, err := DecodeOwned(data)
	if err != nil {
		return Frame{}, err
	}
	frame.Payload = append([]byte(nil), frame.Payload...)
	return frame, nil
}

// DecodeOwned is Decode without the payload copy: the returned Payload
// aliases data. Use it only when the caller owns data and will not modify
// or reuse it while the frame is alive.
func DecodeOwned(data []byte) (Frame, error) {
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
	if topicLen > uint64(len(data)-start) {
		return Frame{}, fmt.Errorf("wire: topic length exceeds frame size")
	}
	end := start + int(topicLen)
	if end == start {
		return Frame{}, fmt.Errorf("wire: frame topic is required")
	}
	return Frame{
		Kind:    kind,
		Topic:   string(data[start:end]),
		Payload: data[end:len(data):len(data)],
	}, nil
}

// WriteStreamFrame writes a length-prefixed frame with a single Write call,
// so a QUIC stream sees one write (and one allocation) per frame instead of
// a separate header write.
func WriteStreamFrame(w io.Writer, frame Frame) error {
	buf, err := AppendStreamFrame(nil, frame)
	if err != nil {
		return err
	}
	if _, err := w.Write(buf); err != nil {
		return fmt.Errorf("wire: write frame: %w", err)
	}
	return nil
}

// AppendStreamFrame appends frame's length-prefixed stream encoding (as
// written by WriteStreamFrame) to dst.
func AppendStreamFrame(dst []byte, frame Frame) ([]byte, error) {
	if frame.Kind == 0 {
		return dst, fmt.Errorf("wire: frame kind is required")
	}
	if frame.Topic == "" {
		return dst, fmt.Errorf("wire: frame topic is required")
	}
	size := EncodedLen(frame)
	if dst == nil {
		dst = make([]byte, 0, quicvarint.Len(uint64(size))+size)
	}
	dst = quicvarint.Append(dst, uint64(size))
	return AppendEncode(dst, frame)
}

// ReadStreamFrame reads one length-prefixed frame. The varint prefix is
// parsed from a stack buffer (quicvarint.NewReader would allocate a wrapper
// for readers that are not io.ByteReaders, such as QUIC streams), and the
// body buffer is owned by the returned frame, so it is not copied again.
func ReadStreamFrame(r io.Reader) (Frame, error) {
	size, err := readVarint(r)
	if err != nil {
		return Frame{}, err
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return Frame{}, fmt.Errorf("wire: read frame body: %w", err)
	}
	return DecodeOwned(data)
}

// readVarint reads a QUIC variable-length integer (RFC 9000 §16). Like
// quicvarint.Read it returns io.EOF only when no byte was read.
func readVarint(r io.Reader) (uint64, error) {
	var b [8]byte
	if _, err := io.ReadFull(r, b[:1]); err != nil {
		return 0, err
	}
	n := 1 << (b[0] >> 6)
	if n > 1 {
		if _, err := io.ReadFull(r, b[1:n]); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return 0, err
		}
	}
	v := uint64(b[0] & 0x3f)
	for _, c := range b[1:n] {
		v = v<<8 | uint64(c)
	}
	return v, nil
}
