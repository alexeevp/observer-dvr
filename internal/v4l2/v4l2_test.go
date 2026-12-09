package v4l2

import (
	"testing"
	"unsafe"
)

// The ioctl request numbers encode struct sizes, so they must match the
// kernel ABI on 64-bit Linux exactly.
func TestStructSizes(t *testing.T) {
	cases := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"capability", unsafe.Sizeof(capability{}), 104},
		{"fmtdesc", unsafe.Sizeof(fmtdesc{}), 64},
		{"format", unsafe.Sizeof(format{}), 208},
		{"requestBuffers", unsafe.Sizeof(requestBuffers{}), 20},
		{"buffer", unsafe.Sizeof(buffer{}), 88},
		{"streamParm", unsafe.Sizeof(streamParm{}), 204},
		{"control", unsafe.Sizeof(control{}), 8},
		{"queryCtrl", unsafe.Sizeof(queryCtrl{}), 68},
		{"frmSizeEnum", unsafe.Sizeof(frmSizeEnum{}), 44},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: size %d, want %d", c.name, c.got, c.want)
		}
	}
	if unsafe.Offsetof(buffer{}.Offset) != 64 || unsafe.Offsetof(buffer{}.Length) != 72 {
		t.Errorf("buffer field offsets are wrong")
	}
}

func TestRequestNumbers(t *testing.T) {
	cases := map[string][2]uintptr{
		"QUERYCAP":   {vidiocQueryCap, 0x80685600},
		"S_FMT":      {vidiocSFmt, 0xc0d05605},
		"REQBUFS":    {vidiocReqBufs, 0xc0145608},
		"QBUF":       {vidiocQBuf, 0xc058560f},
		"DQBUF":      {vidiocDQBuf, 0xc0585611},
		"STREAMON":   {vidiocStreamOn, 0x40045612},
		"S_PARM":     {vidiocSParm, 0xc0cc5616},
		"S_CTRL":     {vidiocSCtrl, 0xc008561c},
		"QUERYCTRL":  {vidiocQueryCtrl, 0xc0445624},
		"ENUM_FRMSZ": {vidiocEnumFrameSize, 0xc02c564a},
		"ENUM_FMT":   {vidiocEnumFmt, 0xc0405602},
		"QUERYBUF":   {vidiocQueryBuf, 0xc0585609},
		"STREAMOFF":  {vidiocStreamOff, 0x40045613},
		"G_CTRL":     {vidiocGCtrl, 0xc008561b},
	}
	for name, c := range cases {
		if c[0] != c[1] {
			t.Errorf("%s: %#x, want %#x", name, c[0], c[1])
		}
	}
}
