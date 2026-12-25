package modem

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"

	"github.com/in-jun/modem-sip-gateway/internal/at"
)

// ErrNoWay means every way to restart a modem has been tried.
var ErrNoWay = errors.New("modem: no way to restart it is left")

// Restart restarts a modem that does not answer, as a power cycle would:
// what the modem keeps stays. The ways are tried in order, one a call, from
// the mildest: the command of 3GPP TS 27.007 section 8.2, the model's own
// way, and a reset of the USB port. It returns the name of the way that was
// tried, and ErrNoWay once way is past the last.
func Restart(ctx context.Context, profile Profile, dev Device, way int) (string, error) {
	ways := []struct {
		name string
		do   func() error
	}{{"AT+CFUN=1,1", func() error {
		port, err := at.OpenSerial(dev.TTY)
		if err != nil {
			return err
		}
		c := at.New(port, func(string) bool { return false }, func(string) {})
		c.Start()
		defer c.Close()
		ctx, cancel := context.WithTimeout(ctx, at.DefaultTimeout)
		defer cancel()
		return c.Run(ctx, "AT+CFUN=1,1")
	}}}
	if profile.Restart != nil {
		ways = append(ways, struct {
			name string
			do   func() error
		}{profile.RestartName, func() error { return profile.Restart(dev) }})
	}
	ways = append(ways, struct {
		name string
		do   func() error
	}{"USB reset", func() error { return usbReset(dev.USB) }})
	if way >= len(ways) {
		return "", ErrNoWay
	}
	return ways[way].name, ways[way].do()
}

// usbReset resets the port a USB device is on (USBDEVFS_RESET).
func usbReset(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	const usbdevfsReset = 0x5514
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), usbdevfsReset, 0); errno != 0 {
		return &os.PathError{Op: "reset", Path: path, Err: errno}
	}
	return nil
}

// quectelRestart restarts the modem through its QMI control device.
func quectelRestart(dev Device) error {
	if dev.Control == "" {
		return errors.New("modem: it has no QMI control device")
	}
	fd, err := syscall.Open(dev.Control, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: dev.Control, Err: err}
	}
	port := os.NewFile(uintptr(fd), dev.Control)
	defer port.Close()
	port.SetWriteDeadline(time.Now().Add(qmiWait))
	return qmiRestart(port)
}
