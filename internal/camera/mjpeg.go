package camera

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const (
	maxMJPEGFrame   = 16 << 20 // larger parts are treated as a broken stream
	maxMJPEGHeaders = 32       // header lines per part
)

var errNotMJPEG = errors.New("not an MJPEG stream: no part boundary found")

// mjpegReader splits a multipart/x-mixed-replace stream into JPEG frames.
//
// Cameras are sloppy with the format, so parsing is lenient: the boundary
// may be declared with or without its leading dashes, parts may omit the
// CRLF before the boundary, and Content-Length is optional. With a
// Content-Length, frames that are not wanted are skipped without copying.
type mjpegReader struct {
	br        *bufio.Reader
	boundary  string // boundary without leading dashes
	inHeaders bool   // the boundary line of the next part has been read
	buf       []byte // reused for parts without Content-Length
}

func newMJPEGReader(r io.Reader, boundary string) *mjpegReader {
	return &mjpegReader{
		br:       bufio.NewReaderSize(r, 64<<10),
		boundary: strings.TrimLeft(strings.TrimSpace(boundary), "-"),
	}
}

// isBoundary reports whether line is a boundary delimiter ("--b" or the
// closing "--b--"), tolerating extra leading dashes and trailing spaces.
func (m *mjpegReader) isBoundary(line []byte) bool {
	line = bytes.TrimRight(line, " \t\r\n")
	if !bytes.HasPrefix(line, []byte("--")) {
		return false
	}
	rest := bytes.TrimLeft(line, "-")
	if m.boundary == "" {
		return false
	}
	return bytes.Equal(rest, []byte(m.boundary)) || bytes.Equal(rest, []byte(m.boundary+"--"))
}

// next returns the next frame. want is called once per frame, after its
// headers have been read; if it returns false the frame is skipped and next
// returns (nil, nil). Each frame is a new slice: workers keep frames for the
// pre-roll buffer and the live view.
func (m *mjpegReader) next(want func() bool) ([]byte, error) {
	if !m.inHeaders {
		if err := m.skipToBoundary(); err != nil {
			return nil, err
		}
	}
	m.inHeaders = false
	length := -1
	for i := 0; ; i++ {
		if i == maxMJPEGHeaders {
			return nil, errors.New("MJPEG part has too many headers")
		}
		line, err := m.br.ReadSlice('\n')
		if err != nil {
			return nil, noEOF(err)
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			break
		}
		if m.isBoundary(line) {
			// An empty part: the next part starts here.
			i, length = -1, -1
			continue
		}
		name, value, ok := bytes.Cut(line, []byte(":"))
		if ok && strings.EqualFold(string(bytes.TrimSpace(name)), "Content-Length") {
			n, err := strconv.Atoi(string(bytes.TrimSpace(value)))
			if err != nil || n < 0 || n > maxMJPEGFrame {
				return nil, fmt.Errorf("bad MJPEG part length %q", bytes.TrimSpace(value))
			}
			length = n
		}
	}
	keep := want()
	if length >= 0 {
		if !keep {
			_, err := m.br.Discard(length)
			return nil, noEOF(err)
		}
		frame := make([]byte, length)
		if _, err := io.ReadFull(m.br, frame); err != nil {
			return nil, noEOF(err)
		}
		return frame, nil
	}
	// No Content-Length: the part ends at the next boundary line.
	m.buf = m.buf[:0]
	for {
		line, err := m.br.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return nil, noEOF(err)
		}
		if err == nil && m.isBoundary(line) {
			m.inHeaders = true
			break
		}
		if keep {
			if len(m.buf)+len(line) > maxMJPEGFrame {
				return nil, errors.New("MJPEG part is too large")
			}
			m.buf = append(m.buf, line...)
		}
	}
	if !keep {
		return nil, nil
	}
	return bytes.Clone(bytes.TrimSuffix(bytes.TrimSuffix(m.buf, []byte("\n")), []byte("\r"))), nil
}

// skipToBoundary reads up to and including the next boundary line.
func (m *mjpegReader) skipToBoundary() error {
	skipped := 0
	for {
		line, err := m.br.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return noEOF(err)
		}
		if err == nil && m.isBoundary(line) {
			return nil
		}
		skipped += len(line)
		if skipped > maxMJPEGFrame {
			return errNotMJPEG
		}
	}
}

// noEOF turns the end of the stream into an error: an MJPEG stream never
// ends on its own, so EOF means the camera closed the connection.
func noEOF(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.New("the camera closed the stream")
	}
	return err
}
