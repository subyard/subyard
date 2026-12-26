package childwork

import "bytes"

// BoundedOutput keeps the first Limit bytes written to it and takes the rest.
type BoundedOutput struct {
	buffer   bytes.Buffer
	Limit    int
	Overflow bool
}

func (buffer *BoundedOutput) Write(value []byte) (int, error) {
	written := len(value)
	remaining := buffer.Limit - buffer.buffer.Len()
	if remaining <= 0 {
		buffer.Overflow = true
		return written, nil
	}
	if len(value) > remaining {
		buffer.Overflow = true
		value = value[:remaining]
	}
	_, _ = buffer.buffer.Write(value)
	return written, nil
}

func (buffer *BoundedOutput) Bytes() []byte  { return buffer.buffer.Bytes() }
func (buffer *BoundedOutput) String() string { return buffer.buffer.String() }
