//go:build linux || darwin

package terminal

import (
	"encoding/binary"

	"golang.org/x/sys/unix"
)

var baud = map[uint32]uint32{9600: unix.B9600, 19200: unix.B19200, 38400: unix.B38400, 57600: unix.B57600, 115200: unix.B115200, 230400: unix.B230400}

func setFlag[T ~uint32 | ~uint64](field *T, mask T, value uint32) {
	if value == 0 {
		*field &^= mask
	} else {
		*field |= mask
	}
}

// RFC 4254 section 8. Apply settings before the child sees the slave.
func configure(fd int, modes string) error {
	t, err := unix.IoctlGetTermios(fd, getAttr)
	if err != nil {
		return err
	}
	t.Iflag |= unix.ICRNL | unix.IXON
	t.Oflag |= unix.OPOST | unix.ONLCR
	controls := map[byte]int{1: unix.VINTR, 2: unix.VQUIT, 3: unix.VERASE, 4: unix.VKILL, 5: unix.VEOF, 6: unix.VEOL, 7: unix.VEOL2, 8: unix.VSTART, 9: unix.VSTOP, 10: unix.VSUSP, 12: unix.VREPRINT, 13: unix.VWERASE, 14: unix.VLNEXT, 18: unix.VDISCARD}
	for len(modes) > 0 {
		op := modes[0]
		if op == 0 || op >= 160 {
			break
		}
		if len(modes) < 5 {
			return unix.EINVAL
		}
		v := binary.BigEndian.Uint32([]byte(modes[1:5]))
		modes = modes[5:]
		if index, ok := controls[op]; ok {
			if v == 255 {
				t.Cc[index] = disabled
			} else if v < 255 {
				t.Cc[index] = byte(v)
			}
			continue
		}
		switch op {
		case 30:
			setFlag(&t.Iflag, unix.IGNPAR, v)
		case 31:
			setFlag(&t.Iflag, unix.PARMRK, v)
		case 32:
			setFlag(&t.Iflag, unix.INPCK, v)
		case 33:
			setFlag(&t.Iflag, unix.ISTRIP, v)
		case 34:
			setFlag(&t.Iflag, unix.INLCR, v)
		case 35:
			setFlag(&t.Iflag, unix.IGNCR, v)
		case 36:
			setFlag(&t.Iflag, unix.ICRNL, v)
		case 38:
			setFlag(&t.Iflag, unix.IXON, v)
		case 39:
			setFlag(&t.Iflag, unix.IXANY, v)
		case 40:
			setFlag(&t.Iflag, unix.IXOFF, v)
		case 41:
			setFlag(&t.Iflag, unix.IMAXBEL, v)
		case 42:
			setFlag(&t.Iflag, unix.IUTF8, v)
		case 50:
			setFlag(&t.Lflag, unix.ISIG, v)
		case 51:
			setFlag(&t.Lflag, unix.ICANON, v)
		case 53:
			setFlag(&t.Lflag, unix.ECHO, v)
		case 54:
			setFlag(&t.Lflag, unix.ECHOE, v)
		case 55:
			setFlag(&t.Lflag, unix.ECHOK, v)
		case 56:
			setFlag(&t.Lflag, unix.ECHONL, v)
		case 57:
			setFlag(&t.Lflag, unix.NOFLSH, v)
		case 58:
			setFlag(&t.Lflag, unix.TOSTOP, v)
		case 59:
			setFlag(&t.Lflag, unix.IEXTEN, v)
		case 60:
			setFlag(&t.Lflag, unix.ECHOCTL, v)
		case 61:
			setFlag(&t.Lflag, unix.ECHOKE, v)
		case 62:
			setFlag(&t.Lflag, unix.PENDIN, v)
		case 70:
			setFlag(&t.Oflag, unix.OPOST, v)
		case 72:
			setFlag(&t.Oflag, unix.ONLCR, v)
		case 73:
			setFlag(&t.Oflag, unix.OCRNL, v)
		case 74:
			setFlag(&t.Oflag, unix.ONOCR, v)
		case 75:
			setFlag(&t.Oflag, unix.ONLRET, v)
		case 92:
			setFlag(&t.Cflag, unix.PARENB, v)
		case 93:
			setFlag(&t.Cflag, unix.PARODD, v)
		case 90:
			if v != 0 {
				t.Cflag = t.Cflag&^unix.CSIZE | unix.CS7
			}
		case 91:
			if v != 0 {
				t.Cflag = t.Cflag&^unix.CSIZE | unix.CS8
			}
		default:
			platformMode(t, op, v)
		}
	}
	return unix.IoctlSetTermios(fd, setAttr, t)
}
