package at

import (
	"os"
	"syscall"
	"unsafe"
)

func ioctl(fd, req, arg uintptr) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, arg); errno != 0 {
		return errno
	}
	return nil
}

// OpenSerial opens a terminal device for exclusive use in raw mode, 115200
// baud, 8 data bits, no parity. Reads can be interrupted by Close.
func OpenSerial(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	fail := func(err error) (*os.File, error) {
		syscall.Close(fd)
		return nil, &os.PathError{Op: "configure", Path: path, Err: err}
	}
	if err := ioctl(uintptr(fd), syscall.TIOCEXCL, 0); err != nil {
		return fail(err)
	}
	var t syscall.Termios
	if err := ioctl(uintptr(fd), syscall.TCGETS, uintptr(unsafe.Pointer(&t))); err != nil {
		return fail(err)
	}
	t.Iflag, t.Oflag, t.Lflag = 0, 0, 0
	t.Cflag = syscall.CS8 | syscall.CREAD | syscall.CLOCAL | syscall.B115200
	t.Ispeed, t.Ospeed = syscall.B115200, syscall.B115200
	t.Cc[syscall.VMIN], t.Cc[syscall.VTIME] = 1, 0
	if err := ioctl(uintptr(fd), syscall.TCSETS, uintptr(unsafe.Pointer(&t))); err != nil {
		return fail(err)
	}
	// Discard what was queued before the port was opened (TCFLSH, TCIOFLUSH).
	const tcflsh, tcioflush = 0x540B, 2
	ioctl(uintptr(fd), tcflsh, tcioflush)
	// A non-blocking descriptor goes to the runtime poller, which is what
	// lets Close interrupt a Read.
	return os.NewFile(uintptr(fd), path), nil
}
