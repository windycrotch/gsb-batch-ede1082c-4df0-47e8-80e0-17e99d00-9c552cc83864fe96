package memfile

import (
	"io"
)

type FileLike interface {
	io.Writer
	io.Seeker
	io.Reader
}

func New() FileLike {
	return &memfile{}
}

// memfile is an in-memory, seekable byte buffer. Writes past the current end
// extend it and zero-fill any gap, mirroring the behaviour of a regular file.
type memfile struct {
	off int64
	buf []byte
}

func (mf *memfile) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	needed := mf.off + int64(len(p))
	if needed > int64(len(mf.buf)) {
		grown := make([]byte, needed)
		copy(grown, mf.buf)
		mf.buf = grown
	}
	n := copy(mf.buf[mf.off:], p)
	mf.off += int64(n)
	return n, nil
}

func (mf *memfile) Read(p []byte) (int, error) {
	if mf.off >= int64(len(mf.buf)) {
		return 0, io.EOF
	}
	n := copy(p, mf.buf[mf.off:])
	mf.off += int64(n)
	return n, nil
}

func (mf *memfile) Seek(off int64, whence int) (int64, error) {
	size := int64(len(mf.buf))
	switch whence {
	case io.SeekStart:
		mf.off = off
	case io.SeekCurrent:
		mf.off += off
	case io.SeekEnd:
		mf.off = size + off
	default:
		return 0, io.ErrUnexpectedEOF
	}
	if mf.off < 0 {
		mf.off = 0
	}
	return mf.off, nil
}
