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
	Profile Profile // of its model
	TTY     string  // the AT command port, e.g. /dev/ttyUSB2
	Card    int     // the ALSA card of its USB audio interface, -1 if none
	Control string  // its QMI control device, e.g. /dev/cdc-wdm0; empty if none
	USB     string  // the device itself, e.g. /dev/bus/usb/003/004
}

func readTrim(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

// Discover lists the connected modems of the models in Profiles.
func Discover(sysfs string) ([]Device, error) {
	var out []Device
	for _, p := range Profiles {
		found, err := discover(sysfs, p)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}

// discover lists the connected modems of one model.
func discover(sysfs string, profile Profile) ([]Device, error) {
	vendor, product, ok := strings.Cut(strings.ToLower(profile.USBID), ":")
	if !ok {
		return nil, fmt.Errorf("modem: USB ID %q is not vendor:product", profile.USBID)
	}
	devs, err := filepath.Glob(filepath.Join(sysfs, "bus/usb/devices/*"))
	if err != nil {
		return nil, err
	}
	var out []Device
	for _, dev := range devs {
		if readTrim(filepath.Join(dev, "idVendor")) != vendor || readTrim(filepath.Join(dev, "idProduct")) != product {
			continue
		}
		d := Device{Profile: profile, Card: -1}
		if bus, err := strconv.Atoi(readTrim(filepath.Join(dev, "busnum"))); err == nil {
			if num, err := strconv.Atoi(readTrim(filepath.Join(dev, "devnum"))); err == nil {
				d.USB = fmt.Sprintf("/dev/bus/usb/%03d/%03d", bus, num)
			}
		}
		ifaces, _ := filepath.Glob(filepath.Join(dev, "*:*"))
		for _, iface := range ifaces {
			if n, err := strconv.ParseInt(readTrim(filepath.Join(iface, "bInterfaceNumber")), 16, 32); err == nil && int(n) == profile.ATInterface {
				if ttys, _ := filepath.Glob(filepath.Join(iface, "ttyUSB*")); len(ttys) > 0 {
					d.TTY = "/dev/" + filepath.Base(ttys[0])
				}
			}
			if controls, _ := filepath.Glob(filepath.Join(iface, "usbmisc/cdc-wdm*")); len(controls) > 0 {
				d.Control = "/dev/" + filepath.Base(controls[0])
			}
			if cards, _ := filepath.Glob(filepath.Join(iface, "sound/card*")); len(cards) > 0 {
				if n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(cards[0]), "card")); err == nil {
					d.Card = n
				}
			}
		}
		if d.TTY != "" {
			out = append(out, d)
		}
	}
	return out, nil
}
