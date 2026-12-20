package modem

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"
)

// The parts of the Qualcomm MSM Interface that restart a modem: a client
// of the device management service is allocated by the control service,
// and sets the operating mode to offline and then to reset.
const (
	qmiControl = 0x00
	qmiDevice  = 0x02 // the device management service

	qmiAllocate         = 0x0022
	qmiSetOperatingMode = 0x002e

	qmiOffline = 3
	qmiReset   = 4
)

// qmiWait is how long an answer is waited for.
var qmiWait = 10 * time.Second

// qmiPort is a QMI control device: each read gives one whole message.
type qmiPort interface {
	io.ReadWriter
	SetReadDeadline(time.Time) error
}

// qmiCall sends one request with a single parameter and returns the
// parameters of the answer to it, by type.
func qmiCall(port qmiPort, service, client byte, transaction uint16, message uint16, parameter []byte) (map[byte][]byte, error) {
	// The transaction ID is one octet at the control service and two
	// elsewhere.
	sdu := []byte{0, byte(transaction)}
	if service != qmiControl {
		sdu = append(sdu, byte(transaction>>8))
	}
	sdu = binary.LittleEndian.AppendUint16(sdu, message)
	sdu = binary.LittleEndian.AppendUint16(sdu, uint16(3+len(parameter)))
	sdu = append(sdu, 0x01)
	sdu = binary.LittleEndian.AppendUint16(sdu, uint16(len(parameter)))
	sdu = append(sdu, parameter...)
	frame := []byte{0x01}
	frame = binary.LittleEndian.AppendUint16(frame, uint16(5+len(sdu)))
	frame = append(frame, 0x00, service, client)
	frame = append(frame, sdu...)
	if _, err := port.Write(frame); err != nil {
		return nil, err
	}
	// An answer has the transaction ID of its request after a flags octet
	// that says it is one: 1 at the control service, 2 elsewhere.
	answer, idLen := byte(0x01), 1
	if service != qmiControl {
		answer, idLen = 0x02, 2
	}
	head := 7 + idLen // where the message ID is
	port.SetReadDeadline(time.Now().Add(qmiWait))
	buf := make([]byte, 4096)
	for {
		n, err := port.Read(buf)
		if err != nil {
			return nil, err
		}
		b := buf[:n]
		// Anything else is an indication, or for another client.
		if n < head+4 || b[0] != 0x01 || b[4] != service || b[5] != client || b[6] != answer ||
			!bytes.Equal(b[7:head], sdu[1:1+idLen]) || binary.LittleEndian.Uint16(b[head:]) != message {
			continue
		}
		out := map[byte][]byte{}
		for tlv := b[head+4:]; len(tlv) >= 3; {
			l := int(binary.LittleEndian.Uint16(tlv[1:]))
			if 3+l > len(tlv) {
				return nil, errors.New("modem: truncated QMI answer")
			}
			out[tlv[0]] = tlv[3 : 3+l]
			tlv = tlv[3+l:]
		}
		// The result: 0 for success, and the error if not.
		if r := out[0x02]; len(r) != 4 || binary.LittleEndian.Uint16(r) != 0 {
			return nil, fmt.Errorf("modem: QMI request %#x failed: % x", message, r)
		}
		return out, nil
	}
}

// qmiRestart restarts the modem behind a QMI control device.
func qmiRestart(port qmiPort) error {
	out, err := qmiCall(port, qmiControl, 0, 1, qmiAllocate, []byte{qmiDevice})
	if err != nil {
		return err
	}
	allocated := out[0x01]
	if len(allocated) != 2 || allocated[0] != qmiDevice {
		return errors.New("modem: no QMI client was allocated")
	}
	if _, err := qmiCall(port, qmiDevice, allocated[1], 1, qmiSetOperatingMode, []byte{qmiOffline}); err != nil {
		return err
	}
	_, err = qmiCall(port, qmiDevice, allocated[1], 2, qmiSetOperatingMode, []byte{qmiReset})
	return err
}
