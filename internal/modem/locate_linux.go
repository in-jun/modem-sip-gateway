package modem

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Device is where the kernel put one modem.
type Device struct {
	TTY     string // the AT command port, e.g. /dev/ttyUSB2
	Card    int    // the ALSA card of its USB audio interface, -1 if none
	Control string // its QMI control device, e.g. /dev/cdc-wdm0; empty if none
	USB     string // the device itself, e.g. /dev/bus/usb/003/004; empty if it is none
}

func readTrim(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

// Locate tells where the kernel put the modem whose AT command port is tty,
// which may be a link to it.
func Locate(sysfs, tty string) (Device, error) {
	port, err := filepath.EvalSymlinks(tty)
	if err != nil {
		return Device{}, fmt.Errorf("modem: %w", err)
	}
	d := Device{TTY: port, Card: -1}
	dev, err := filepath.EvalSymlinks(filepath.Join(sysfs, "class/tty", filepath.Base(port), "device"))
	if err != nil {
		return Device{}, fmt.Errorf("modem: %w", err)
	}
	// The port is of an interface of the USB device, which has a number.
	for readTrim(filepath.Join(dev, "devnum")) == "" {
		if dev == filepath.Dir(dev) {
			return d, nil
		}
		dev = filepath.Dir(dev)
	}
	bus, _ := strconv.Atoi(readTrim(filepath.Join(dev, "busnum")))
	num, _ := strconv.Atoi(readTrim(filepath.Join(dev, "devnum")))
	d.USB = fmt.Sprintf("/dev/bus/usb/%03d/%03d", bus, num)
	if controls, _ := filepath.Glob(filepath.Join(dev, "*:*/usbmisc/cdc-wdm*")); len(controls) > 0 {
		d.Control = "/dev/" + filepath.Base(controls[0])
	}
	if cards, _ := filepath.Glob(filepath.Join(dev, "*:*/sound/card*")); len(cards) > 0 {
		if n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(cards[0]), "card")); err == nil {
			d.Card = n
		}
	}
	return d, nil
}
