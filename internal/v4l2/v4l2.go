// Package v4l2 is a minimal pure-Go (no cgo) wrapper around the Linux
// Video4Linux2 capture API. It supports exactly what Observer needs:
// querying capabilities, choosing a pixel format and frame size, setting the
// frame rate, reading and writing controls and streaming via mmap buffers.
package v4l2

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Capability flags (linux/videodev2.h).
const (
	capVideoCapture = 0x00000001
	capStreaming    = 0x04000000
	capDeviceCaps   = 0x80000000
)

const (
	bufTypeVideoCapture = 1
	memoryMmap          = 1
	frmsizeDiscrete     = 1
	frmsizeContinuous   = 2
	frmsizeStepwise     = 3
	ctrlFlagDisabled    = 0x0001
)

// Pixel formats used by Observer.
var (
	PixFmtMJPEG = fourcc('M', 'J', 'P', 'G')
	PixFmtJPEG  = fourcc('J', 'P', 'E', 'G')
	PixFmtYUYV  = fourcc('Y', 'U', 'Y', 'V')
)

// Control IDs.
const (
	CIDBrightness   = 0x00980900
	CIDAutogain     = 0x00980912
	CIDExposureAuto = 0x009a0901
)

// Exposure auto modes.
const (
	ExposureAuto             = 0
	ExposureManual           = 1
	ExposureAperturePriority = 3
)

func fourcc(a, b, c, d byte) uint32 {
	return uint32(a) | uint32(b)<<8 | uint32(c)<<16 | uint32(d)<<24
}

// FourCCString renders a pixel format code as text, e.g. "MJPG".
func FourCCString(f uint32) string {
	return string([]byte{byte(f), byte(f >> 8), byte(f >> 16), byte(f >> 24)})
}

const (
	iocWrite = 1
	iocRead  = 2
)

func ioc(dir, nr, size uintptr) uintptr {
	return dir<<30 | size<<16 | uintptr('V')<<8 | nr
}

type capability struct {
	Driver       [16]byte
	Card         [32]byte
	BusInfo      [32]byte
	Version      uint32
	Capabilities uint32
	DeviceCaps   uint32
	Reserved     [3]uint32
}

type fmtdesc struct {
	Index       uint32
	Type        uint32
	Flags       uint32
	Description [32]byte
	PixelFormat uint32
	MbusCode    uint32
	Reserved    [3]uint32
}

type pixFormat struct {
	Width        uint32
	Height       uint32
	PixelFormat  uint32
	Field        uint32
	BytesPerLine uint32
	SizeImage    uint32
	Colorspace   uint32
	Priv         uint32
	Flags        uint32
	YcbcrEnc     uint32
	Quantization uint32
	XferFunc     uint32
}

// format mirrors struct v4l2_format on 64-bit systems: the union starts at
// offset 8 because one of its members contains pointers.
type format struct {
	Type uint32
	_    uint32
	Pix  pixFormat
	_    [200 - 48]byte
}

type requestBuffers struct {
	Count        uint32
	Type         uint32
	Memory       uint32
	Capabilities uint32
	Flags        uint8
	Reserved     [3]uint8
}

// buffer mirrors struct v4l2_buffer on 64-bit systems (88 bytes).
type buffer struct {
	Index         uint32
	Type          uint32
	BytesUsed     uint32
	Flags         uint32
	Field         uint32
	_             uint32
	TimestampSec  int64
	TimestampUsec int64
	Timecode      [16]byte
	Sequence      uint32
	Memory        uint32
	Offset        uint32
	_             uint32
	Length        uint32
	Reserved2     uint32
	RequestFD     uint32
	_             uint32
}

type streamParm struct {
	Type         uint32
	Capability   uint32
	CaptureMode  uint32
	TPFNum       uint32
	TPFDen       uint32
	ExtendedMode uint32
	ReadBuffers  uint32
	Reserved     [4]uint32
	_            [200 - 40]byte
}

type control struct {
	ID    uint32
	Value int32
}

type queryCtrl struct {
	ID       uint32
	Type     uint32
	Name     [32]byte
	Minimum  int32
	Maximum  int32
	Step     int32
	Default  int32
	Flags    uint32
	Reserved [2]uint32
}

type frmSizeEnum struct {
	Index       uint32
	PixelFormat uint32
	Type        uint32
	Data        [6]uint32
	Reserved    [2]uint32
}

var (
	vidiocQueryCap      = ioc(iocRead, 0, unsafe.Sizeof(capability{}))
	vidiocEnumFmt       = ioc(iocRead|iocWrite, 2, unsafe.Sizeof(fmtdesc{}))
	vidiocSFmt          = ioc(iocRead|iocWrite, 5, unsafe.Sizeof(format{}))
	vidiocReqBufs       = ioc(iocRead|iocWrite, 8, unsafe.Sizeof(requestBuffers{}))
	vidiocQueryBuf      = ioc(iocRead|iocWrite, 9, unsafe.Sizeof(buffer{}))
	vidiocQBuf          = ioc(iocRead|iocWrite, 15, unsafe.Sizeof(buffer{}))
	vidiocDQBuf         = ioc(iocRead|iocWrite, 17, unsafe.Sizeof(buffer{}))
	vidiocStreamOn      = ioc(iocWrite, 18, 4)
	vidiocStreamOff     = ioc(iocWrite, 19, 4)
	vidiocSParm         = ioc(iocRead|iocWrite, 22, unsafe.Sizeof(streamParm{}))
	vidiocGCtrl         = ioc(iocRead|iocWrite, 27, unsafe.Sizeof(control{}))
	vidiocSCtrl         = ioc(iocRead|iocWrite, 28, unsafe.Sizeof(control{}))
	vidiocQueryCtrl     = ioc(iocRead|iocWrite, 36, unsafe.Sizeof(queryCtrl{}))
	vidiocEnumFrameSize = ioc(iocRead|iocWrite, 74, unsafe.Sizeof(frmSizeEnum{}))
)

func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	for {
		_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
		if e == unix.EINTR {
			continue
		}
		if e != 0 {
			return e
		}
		return nil
	}
}

func cstr(b []byte) string {
	if i := strings.IndexByte(string(b), 0); i >= 0 {
		b = b[:i]
	}
	return strings.TrimSpace(string(b))
}

// Info describes a V4L2 device node.
type Info struct {
	Driver  string
	Card    string
	BusInfo string
	Capture bool // node can stream video frames
}

// Size is a frame size in pixels.
type Size struct {
	Width  int
	Height int
}

func (s Size) String() string { return fmt.Sprintf("%dx%d", s.Width, s.Height) }

// Control describes an integer device control.
type Control struct {
	Min, Max, Step, Default int32
}

// ErrTimeout is returned by ReadFrame when no frame arrived in time.
var ErrTimeout = errors.New("v4l2: timeout waiting for frame")

func openFD(path string) (int, error) {
	return unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
}

// QueryInfo opens the node briefly and reads its capabilities.
func QueryInfo(path string) (Info, error) {
	fd, err := openFD(path)
	if err != nil {
		return Info{}, err
	}
	defer unix.Close(fd)
	return queryInfo(fd)
}

func queryInfo(fd int) (Info, error) {
	var c capability
	if err := ioctl(fd, vidiocQueryCap, unsafe.Pointer(&c)); err != nil {
		return Info{}, fmt.Errorf("VIDIOC_QUERYCAP: %w", err)
	}
	caps := c.Capabilities
	if caps&capDeviceCaps != 0 {
		caps = c.DeviceCaps
	}
	return Info{
		Driver:  cstr(c.Driver[:]),
		Card:    cstr(c.Card[:]),
		BusInfo: cstr(c.BusInfo[:]),
		Capture: caps&capVideoCapture != 0 && caps&capStreaming != 0,
	}, nil
}

// Device is an open capture device.
type Device struct {
	fd        int
	bufs      [][]byte
	streaming bool
	Info      Info
	Format    uint32
	Size      Size
}

// Open opens a capture device node.
func Open(path string) (*Device, error) {
	fd, err := openFD(path)
	if err != nil {
		return nil, err
	}
	info, err := queryInfo(fd)
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	if !info.Capture {
		unix.Close(fd)
		return nil, fmt.Errorf("%s is not a streaming capture device", path)
	}
	return &Device{fd: fd, Info: info}, nil
}

// Formats lists the supported pixel formats.
func (d *Device) Formats() []uint32 {
	var out []uint32
	for i := uint32(0); i < 64; i++ {
		f := fmtdesc{Index: i, Type: bufTypeVideoCapture}
		if ioctl(d.fd, vidiocEnumFmt, unsafe.Pointer(&f)) != nil {
			break
		}
		out = append(out, f.PixelFormat)
	}
	return out
}

var commonSizes = []Size{
	{320, 240}, {640, 480}, {800, 600}, {1024, 768},
	{1280, 720}, {1280, 960}, {1600, 1200}, {1920, 1080},
}

// FrameSizes lists the frame sizes supported for a pixel format.
func (d *Device) FrameSizes(pix uint32) []Size {
	var out []Size
	for i := uint32(0); i < 256; i++ {
		f := frmSizeEnum{Index: i, PixelFormat: pix}
		if ioctl(d.fd, vidiocEnumFrameSize, unsafe.Pointer(&f)) != nil {
			break
		}
		if f.Type == frmsizeDiscrete {
			out = append(out, Size{int(f.Data[0]), int(f.Data[1])})
			continue
		}
		if f.Type == frmsizeContinuous || f.Type == frmsizeStepwise {
			minW, maxW, minH, maxH := int(f.Data[0]), int(f.Data[1]), int(f.Data[3]), int(f.Data[4])
			for _, s := range commonSizes {
				if s.Width >= minW && s.Width <= maxW && s.Height >= minH && s.Height <= maxH {
					out = append(out, s)
				}
			}
			break
		}
	}
	return out
}

// SetFormat negotiates the pixel format and frame size. The driver may adjust
// the size; the result is stored in d.Size.
func (d *Device) SetFormat(pix uint32, s Size) error {
	f := format{Type: bufTypeVideoCapture}
	f.Pix.Width = uint32(s.Width)
	f.Pix.Height = uint32(s.Height)
	f.Pix.PixelFormat = pix
	if err := ioctl(d.fd, vidiocSFmt, unsafe.Pointer(&f)); err != nil {
		return fmt.Errorf("VIDIOC_S_FMT: %w", err)
	}
	if f.Pix.PixelFormat != pix {
		return fmt.Errorf("driver refused pixel format %s", FourCCString(pix))
	}
	d.Format = f.Pix.PixelFormat
	d.Size = Size{int(f.Pix.Width), int(f.Pix.Height)}
	return nil
}

// SetFPS asks the driver for a frame rate. Drivers round to what the sensor
// supports, so callers should still throttle in software.
func (d *Device) SetFPS(fps int) error {
	p := streamParm{Type: bufTypeVideoCapture, TPFNum: 1, TPFDen: uint32(fps)}
	if err := ioctl(d.fd, vidiocSParm, unsafe.Pointer(&p)); err != nil {
		return fmt.Errorf("VIDIOC_S_PARM: %w", err)
	}
	return nil
}

// QueryControl returns the range of a control, or false if unsupported.
func (d *Device) QueryControl(id uint32) (Control, bool) {
	q := queryCtrl{ID: id}
	if ioctl(d.fd, vidiocQueryCtrl, unsafe.Pointer(&q)) != nil || q.Flags&ctrlFlagDisabled != 0 {
		return Control{}, false
	}
	return Control{Min: q.Minimum, Max: q.Maximum, Step: q.Step, Default: q.Default}, true
}

// GetControl reads a control value.
func (d *Device) GetControl(id uint32) (int32, error) {
	c := control{ID: id}
	err := ioctl(d.fd, vidiocGCtrl, unsafe.Pointer(&c))
	return c.Value, err
}

// SetControl writes a control value.
func (d *Device) SetControl(id uint32, v int32) error {
	c := control{ID: id, Value: v}
	return ioctl(d.fd, vidiocSCtrl, unsafe.Pointer(&c))
}

// Start allocates mmap buffers and starts streaming.
func (d *Device) Start(n int) error {
	rb := requestBuffers{Count: uint32(n), Type: bufTypeVideoCapture, Memory: memoryMmap}
	if err := ioctl(d.fd, vidiocReqBufs, unsafe.Pointer(&rb)); err != nil {
		return fmt.Errorf("VIDIOC_REQBUFS: %w", err)
	}
	if rb.Count == 0 {
		return errors.New("driver allocated no buffers")
	}
	for i := uint32(0); i < rb.Count; i++ {
		b := buffer{Index: i, Type: bufTypeVideoCapture, Memory: memoryMmap}
		if err := ioctl(d.fd, vidiocQueryBuf, unsafe.Pointer(&b)); err != nil {
			return fmt.Errorf("VIDIOC_QUERYBUF: %w", err)
		}
		mem, err := unix.Mmap(d.fd, int64(b.Offset), int(b.Length), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		if err != nil {
			return fmt.Errorf("mmap: %w", err)
		}
		d.bufs = append(d.bufs, mem)
		if err := ioctl(d.fd, vidiocQBuf, unsafe.Pointer(&b)); err != nil {
			return fmt.Errorf("VIDIOC_QBUF: %w", err)
		}
	}
	t := uint32(bufTypeVideoCapture)
	if err := ioctl(d.fd, vidiocStreamOn, unsafe.Pointer(&t)); err != nil {
		return fmt.Errorf("VIDIOC_STREAMON: %w", err)
	}
	d.streaming = true
	return nil
}

// ReadFrame waits for the next frame. If want is not nil and returns false,
// the buffer is handed back to the driver untouched and ReadFrame returns
// (nil, nil); otherwise it returns a copy of the frame data.
func (d *Device) ReadFrame(timeout time.Duration, want func() bool) ([]byte, error) {
	deadline := time.Now().Add(timeout)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return nil, ErrTimeout
		}
		fds := []unix.PollFd{{Fd: int32(d.fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, int(left/time.Millisecond)+1)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("poll: %w", err)
		}
		if n == 0 {
			return nil, ErrTimeout
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 && fds[0].Revents&unix.POLLIN == 0 {
			return nil, fmt.Errorf("device error (revents=%#x)", fds[0].Revents)
		}
		b := buffer{Type: bufTypeVideoCapture, Memory: memoryMmap}
		if err := ioctl(d.fd, vidiocDQBuf, unsafe.Pointer(&b)); err != nil {
			if err == unix.EAGAIN {
				continue
			}
			return nil, fmt.Errorf("VIDIOC_DQBUF: %w", err)
		}
		if want != nil && !want() {
			if err := ioctl(d.fd, vidiocQBuf, unsafe.Pointer(&b)); err != nil {
				return nil, fmt.Errorf("VIDIOC_QBUF: %w", err)
			}
			return nil, nil
		}
		var data []byte
		if int(b.Index) < len(d.bufs) && int(b.BytesUsed) <= len(d.bufs[b.Index]) {
			data = make([]byte, b.BytesUsed)
			copy(data, d.bufs[b.Index][:b.BytesUsed])
		}
		if err := ioctl(d.fd, vidiocQBuf, unsafe.Pointer(&b)); err != nil {
			return nil, fmt.Errorf("VIDIOC_QBUF: %w", err)
		}
		if len(data) == 0 {
			continue // empty or corrupted buffer, wait for the next one
		}
		return data, nil
	}
}

// Close stops streaming and releases all resources.
func (d *Device) Close() error {
	if d.streaming {
		t := uint32(bufTypeVideoCapture)
		_ = ioctl(d.fd, vidiocStreamOff, unsafe.Pointer(&t))
		d.streaming = false
	}
	for _, b := range d.bufs {
		_ = unix.Munmap(b)
	}
	d.bufs = nil
	if d.fd >= 0 {
		err := unix.Close(d.fd)
		d.fd = -1
		return err
	}
	return nil
}

// Exists reports whether a device node path is still present.
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
