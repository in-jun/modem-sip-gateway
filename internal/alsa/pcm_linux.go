// Package alsa reads and writes 16-bit mono audio on an ALSA PCM device
// through the kernel interface (include/uapi/sound/asound.h).
package alsa

import (
	"fmt"
	"sync/atomic"
	"syscall"
	"unsafe"
)

type mask struct{ bits [8]uint32 }

type interval struct {
	min, max uint32
	flags    uint32 // bit 0 openmin, 1 openmax, 2 integer, 3 empty
}

// hwParams is struct snd_pcm_hw_params.
type hwParams struct {
	flags     uint32
	masks     [3]mask // access, format, subformat
	_         [5]mask
	intervals [12]interval // from sample bits to tick time
	_         [9]interval
	rmask     uint32
	cmask     uint32
	info      uint32
	msbits    uint32
	rateNum   uint32
	rateDen   uint32
	fifoSize  uint64
	_         [64]byte
}

// swParams is struct snd_pcm_sw_params.
type swParams struct {
	tstampMode       int32
	periodStep       uint32
	sleepMin         uint32
	availMin         uint64
	xferAlign        uint64
	startThreshold   uint64
	stopThreshold    uint64
	silenceThreshold uint64
	silenceSize      uint64
	boundary         uint64
	proto            uint32
	tstampType       uint32
	_                [56]byte
}

// xferi is struct snd_xferi.
type xferi struct {
	result int64
	buf    unsafe.Pointer
	frames uint64
}

const (
	maskAccess    = 0
	maskFormat    = 1
	maskSubformat = 2

	// Indexes into hwParams.intervals.
	ivChannels   = 2
	ivRate       = 3
	ivPeriodSize = 5
	ivBufferSize = 9

	accessRWInterleaved = 3
	formatS16LE         = 2
	subformatStd        = 0

	ioctlHWParams = 0xC2604111
	ioctlSWParams = 0xC0884113
	ioctlPrepare  = 0x4140
	ioctlDrop     = 0x4143
	ioctlWritei   = 0x40184150
	ioctlReadi    = 0x80184151
)

// Period is the number of frames captured at a time: 20 ms at 8000 Hz.
const Period = 160

// What is captured may wait in the device for a reader that is late. What
// is played waits in the device as long as its buffer is, since that is
// kept full: it takes 10 ms at a time and holds as little as lets the
// writer be late by that long.
const (
	captureBuffer  = 8 * Period
	playbackPeriod = Period / 2
	playbackBuffer = 2 * playbackPeriod
)

// PCM is an open capture or playback device.
type PCM struct {
	fd      int
	capture bool
	xruns   atomic.Int64
}

func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	for {
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
		switch errno {
		case 0:
			return nil
		case syscall.EINTR:
		default:
			return errno
		}
	}
}

// Open opens device 0 of a card for 16-bit mono audio at rate Hz. A playback
// device starts playing once its buffer is full.
func Open(card int, capture bool, rate int) (*PCM, error) {
	path, flags := fmt.Sprintf("/dev/snd/pcmC%dD0p", card), syscall.O_WRONLY
	if capture {
		path, flags = fmt.Sprintf("/dev/snd/pcmC%dD0c", card), syscall.O_RDONLY
	}
	// Opening without O_NONBLOCK would wait for a busy device to be freed.
	fd, err := syscall.Open(path, flags|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("alsa: open %s: %w", path, err)
	}
	p := &PCM{fd: fd, capture: capture}
	if err := p.configure(rate); err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("alsa: configure %s: %w", path, err)
	}
	return p, nil
}

func (p *PCM) configure(rate int) error {
	if err := syscall.SetNonblock(p.fd, false); err != nil {
		return err
	}
	var hw hwParams
	for i := range hw.masks {
		for j := range hw.masks[i].bits {
			hw.masks[i].bits[j] = ^uint32(0)
		}
	}
	for i := range hw.intervals {
		hw.intervals[i].max = ^uint32(0)
	}
	hw.rmask = ^uint32(0)
	hw.info = ^uint32(0)
	only := func(m int, bit uint) { hw.masks[m].bits = [8]uint32{1 << bit} }
	exactly := func(i int, v uint32) { hw.intervals[i] = interval{min: v, max: v, flags: 1 << 2} }
	only(maskAccess, accessRWInterleaved)
	only(maskFormat, formatS16LE)
	only(maskSubformat, subformatStd)
	exactly(ivChannels, 1)
	exactly(ivRate, uint32(rate))
	period, buffer := uint32(playbackPeriod), uint32(playbackBuffer)
	if p.capture {
		period, buffer = Period, captureBuffer
	}
	exactly(ivPeriodSize, period)
	exactly(ivBufferSize, buffer)
	if err := ioctl(p.fd, ioctlHWParams, unsafe.Pointer(&hw)); err != nil {
		return fmt.Errorf("hardware parameters: %w", err)
	}
	sw := swParams{
		periodStep:     1,
		availMin:       uint64(period),
		startThreshold: 1,
		stopThreshold:  uint64(buffer),
	}
	if !p.capture {
		sw.startThreshold = uint64(buffer)
	}
	if err := ioctl(p.fd, ioctlSWParams, unsafe.Pointer(&sw)); err != nil {
		return fmt.Errorf("software parameters: %w", err)
	}
	return ioctl(p.fd, ioctlPrepare, nil)
}

// transfer moves all of frames, recovering from an overrun or underrun.
func (p *PCM) transfer(req uintptr, frames []int16) error {
	for len(frames) > 0 {
		x := xferi{buf: unsafe.Pointer(&frames[0]), frames: uint64(len(frames))}
		err := ioctl(p.fd, req, unsafe.Pointer(&x))
		if err == syscall.EPIPE {
			p.xruns.Add(1)
			if err := ioctl(p.fd, ioctlPrepare, nil); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		frames = frames[x.result:]
	}
	return nil
}

// Read fills frames with captured audio, waiting for it.
func (p *PCM) Read(frames []int16) error { return p.transfer(ioctlReadi, frames) }

// Write plays frames, waiting for room in the device buffer.
func (p *PCM) Write(frames []int16) error { return p.transfer(ioctlWritei, frames) }

// Xruns returns how many times the device ran dry while playing, or
// over while capturing, for want of a writer or reader in time.
func (p *PCM) Xruns() int { return int(p.xruns.Load()) }

// Stop makes a Read or Write that is waiting return with an error. The
// device is of no use afterwards.
func (p *PCM) Stop() { ioctl(p.fd, ioctlDrop, nil) }

// Close closes the device. No Read or Write may be in progress.
func (p *PCM) Close() error { return syscall.Close(p.fd) }
