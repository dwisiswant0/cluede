package archive

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	// gzipMagic starts every member this package writes: the two magic
	// bytes and the deflate method.
	gzipMagic = "\x1f\x8b\x08"
	scanChunk = 64 << 10
)

// ErrCorrupt reports a generation file that is damaged beyond a torn tail.
var ErrCorrupt = errors.New("corrupt archive generation")

// countingReader counts the bytes read through it.
type countingReader struct {
	src io.Reader
	n   int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	count, err := c.src.Read(p)
	c.n += int64(count)

	return count, err //nolint:wrapcheck // io.Reader errors, io.EOF included, must pass through unchanged
}

// memberReader decodes a generation file one gzip member at a time, so it
// knows where each member starts. That is what lets it tell a torn trailing
// member, which it ends quietly, from damage in the middle of the file, which
// it reports.
type memberReader struct {
	file    *os.File
	size    int64
	counter *countingReader
	buf     *bufio.Reader // a ByteReader, so gzip never reads past a member
	gzr     *gzip.Reader
	start   int64 // offset of the member being decoded
	err     error // sticky
}

func newMemberReader(file *os.File) (*memberReader, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat: %w", err)
	}

	counter := &countingReader{src: file, n: 0}
	buf := bufio.NewReader(counter)

	gzr, err := gzip.NewReader(buf)
	if err != nil {
		return nil, fmt.Errorf("first member: %w", err)
	}

	gzr.Multistream(false)

	return &memberReader{file: file, size: info.Size(), counter: counter, buf: buf, gzr: gzr, start: 0, err: nil}, nil
}

func (m *memberReader) Read(p []byte) (int, error) {
	for m.err == nil {
		count, err := m.gzr.Read(p)

		switch {
		case err == nil:
			return count, nil
		case errors.Is(err, io.EOF):
			err = m.nextMember()
		case errors.Is(err, io.ErrUnexpectedEOF):
			err = m.tornTail()
		case isDataError(err):
			err = fmt.Errorf("%w: member at offset %d: %w", ErrCorrupt, m.start, err)
		}

		m.err = err

		// With no data and no error, a member ended and another began: go on
		// reading rather than return an empty read.
		if count > 0 || err != nil {
			return count, err
		}
	}

	return 0, m.err
}

// Close closes the file. The deflate reader's own Close only repeats an error
// that Read has already returned.
func (m *memberReader) Close() error {
	_ = m.gzr.Close()

	return m.file.Close() //nolint:wrapcheck // *os.File errors already name the file
}

// offset is the file position of the next undecoded byte.
func (m *memberReader) offset() int64 { return m.counter.n - int64(m.buf.Buffered()) }

// nextMember starts decoding the member after the one that just ended, and
// returns io.EOF when the file ends there.
func (m *memberReader) nextMember() error {
	m.start = m.offset()

	err := m.gzr.Reset(m.buf)

	switch {
	case err == nil:
		m.gzr.Multistream(false)

		return nil
	case errors.Is(err, io.EOF):
		return io.EOF // the previous member was the last
	case errors.Is(err, io.ErrUnexpectedEOF):
		return m.tornTail()
	case errors.Is(err, gzip.ErrHeader):
		zeros, zerr := m.restIsZero()
		if zerr != nil {
			return zerr
		}

		if zeros {
			return io.EOF
		}

		return fmt.Errorf("%w: bad gzip header at offset %d", ErrCorrupt, m.start)
	default:
		return fmt.Errorf("read gzip header at offset %d: %w", m.start, err)
	}
}

// tornTail decides what a truncation error in the member starting at m.start
// means. A crash during an append leaves a torn member as the last thing in
// the file, so it is io.EOF if nothing that decodes follows it. If an intact
// member follows, the truncation is damage in the middle of the file, such as
// a corrupted header length, and ending the stream there would silently drop
// the members after it.
//
// Looking for "an intact member" means decoding one completely, checksum
// included, from an offset where the gzip magic appears: compressed data holds
// those three bytes by chance, so the magic alone proves nothing. A torn
// member that embeds a whole valid gzip stream (for example stored, not
// compressed, data) is reported as corrupt; that errs on the side of not
// dropping bytes.
func (m *memberReader) tornTail() error {
	found, err := laterMemberExists(m.file, m.size, m.start)
	if err != nil {
		return err
	}

	if found {
		return fmt.Errorf("%w: member at offset %d is truncated but intact data follows", ErrCorrupt, m.start)
	}

	return io.EOF
}

// restIsZero reports whether every byte from m.start to the end is zero, the
// padding some filesystems leave after a crash.
func (m *memberReader) restIsZero() (bool, error) {
	buf := make([]byte, scanChunk)

	for pos := m.start; pos < m.size; {
		want := min(int64(len(buf)), m.size-pos)

		_, err := io.ReadFull(io.NewSectionReader(m.file, pos, want), buf[:want])
		if err != nil {
			return false, fmt.Errorf("read tail: %w", err)
		}

		if len(bytes.Trim(buf[:want], "\x00")) != 0 {
			return false, nil
		}

		pos += want
	}

	return true, nil
}

// isDataError reports whether err says the compressed data is bad, as
// opposed to the file being unreadable.
func isDataError(err error) bool {
	_, corrupt := errors.AsType[flate.CorruptInputError](err)

	return corrupt || errors.Is(err, gzip.ErrChecksum) || errors.Is(err, gzip.ErrHeader)
}

// laterMemberExists reports whether a complete, checksum-valid gzip member
// can be decoded from any offset after start.
func laterMemberExists(file *os.File, size, start int64) (bool, error) {
	buf := make([]byte, scanChunk)

	for pos := start + 1; pos < size; {
		want := min(int64(len(buf)), size-pos)

		_, err := io.ReadFull(io.NewSectionReader(file, pos, want), buf[:want])
		if err != nil {
			return false, fmt.Errorf("scan after torn member: %w", err)
		}

		chunk := buf[:want]

		for from := 0; from < len(chunk); {
			idx := bytes.Index(chunk[from:], []byte(gzipMagic))
			if idx < 0 {
				break
			}

			if decodesCompletely(file, pos+int64(from+idx), size) {
				return true, nil
			}

			from += idx + 1
		}

		if pos+want >= size {
			break
		}

		// Overlap, so a magic that straddles two chunks is still seen.
		pos += want - int64(len(gzipMagic)-1)
	}

	return false, nil
}

// decodesCompletely reports whether one gzip member starting at off decodes
// to its end with a valid checksum.
func decodesCompletely(file *os.File, off, size int64) bool {
	gzr, err := gzip.NewReader(bufio.NewReader(io.NewSectionReader(file, off, size-off)))
	if err != nil {
		return false
	}

	gzr.Multistream(false)

	sink := make([]byte, scanChunk)

	for {
		_, err = gzr.Read(sink)
		if errors.Is(err, io.EOF) {
			return true
		}

		if err != nil {
			return false
		}
	}
}
