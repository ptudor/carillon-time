package refclock

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/ptudor/carillon-time/internal/serial"
)

const (
	ubxClassCFG = 0x06
	ubxIDPRT    = 0x00
	ubxUART1    = 0x01
)

var errUBXTimeout = errors.New("u-blox response timed out")

type ubloxSerial interface {
	serialReader
	SetNMEABaud(int) error
	WriteAll([]byte, time.Duration) error
}

type ubloxTiming struct {
	desiredProbe time.Duration
	defaultProbe time.Duration
	verify       time.Duration
	retry        time.Duration
}

var normalUBloxTiming = ubloxTiming{
	desiredProbe: 750 * time.Millisecond,
	defaultProbe: 3 * time.Second,
	verify:       2 * time.Second,
	retry:        500 * time.Millisecond,
}

func openNMEASerial(cfg NMEAConfig) (serialReader, bool, error) {
	p, err := serial.OpenNMEA(cfg.Device, cfg.Baud)
	if err != nil {
		return nil, false, err
	}
	if cfg.Receiver == "" {
		return p, false, nil
	}
	changed, err := configureUBloxBaud(p, cfg.DefaultBaud, cfg.Baud, normalUBloxTiming)
	if err != nil {
		_ = p.Close()
		return nil, false, fmt.Errorf("serial: configure u-blox UART1 on %s: %w", cfg.Device, err)
	}
	return p, changed, nil
}

// configureUBloxBaud keeps p open throughout. That continuity matters when a
// USB bridge drives receiver power from PWREN#: closing the last tty handle
// can suspend the bridge and return a batteryless receiver to defaultBaud.
func configureUBloxBaud(p ubloxSerial, defaultBaud, desiredBaud int, timing ubloxTiming) (bool, error) {
	current, err := pollUBXPRT(p, timing.desiredProbe, timing.retry)
	if err == nil {
		if got := int(binary.LittleEndian.Uint32(current[8:12])); got != desiredBaud {
			return false, fmt.Errorf("reply at %d baud reports UART1 baud %d", desiredBaud, got)
		}
		return false, nil
	}
	if !errors.Is(err, errUBXTimeout) {
		return false, fmt.Errorf("probe at desired baud %d: %w", desiredBaud, err)
	}

	if err := p.SetNMEABaud(defaultBaud); err != nil {
		return false, err
	}
	current, err = pollUBXPRT(p, timing.defaultProbe, timing.retry)
	if err != nil {
		return false, fmt.Errorf("probe at default baud %d: %w", defaultBaud, err)
	}
	if got := int(binary.LittleEndian.Uint32(current[8:12])); got != defaultBaud {
		return false, fmt.Errorf("reply at %d baud reports UART1 baud %d", defaultBaud, got)
	}

	wanted := append([]byte(nil), current...)
	binary.LittleEndian.PutUint32(wanted[8:12], uint32(desiredBaud))
	set := makeUBX(ubxClassCFG, ubxIDPRT, wanted)
	if err := p.WriteAll(set, time.Second); err != nil {
		return false, fmt.Errorf("set UART1 baud: %w", err)
	}
	// WriteAll means the frame is in the tty output queue. Give its 10-bit
	// characters time to leave before changing the host side of the tty.
	wireTime := time.Duration(len(set)*10) * time.Second / time.Duration(defaultBaud)
	time.Sleep(wireTime + 25*time.Millisecond)
	if err := p.SetNMEABaud(desiredBaud); err != nil {
		return false, err
	}
	verified, err := pollUBXPRT(p, timing.verify, timing.retry)
	if err != nil {
		return false, fmt.Errorf("verify at desired baud %d: %w", desiredBaud, err)
	}
	if !bytes.Equal(verified, wanted) {
		return false, fmt.Errorf("UART1 readback differs after baud switch: wanted %x, got %x", wanted, verified)
	}
	return true, nil
}

func pollUBXPRT(p ubloxSerial, timeout, retry time.Duration) ([]byte, error) {
	deadline := time.Now().Add(timeout)
	nextPoll := time.Time{}
	var pending []byte
	buf := make([]byte, 2048)
	request := makeUBX(ubxClassCFG, ubxIDPRT, []byte{ubxUART1})
	for {
		now := time.Now()
		if !now.Before(deadline) {
			return nil, errUBXTimeout
		}
		if nextPoll.IsZero() || !now.Before(nextPoll) {
			if err := p.WriteAll(request, time.Second); err != nil {
				return nil, err
			}
			nextPoll = now.Add(retry)
		}
		wait := time.Until(deadline)
		if untilPoll := time.Until(nextPoll); untilPoll > 0 && untilPoll < wait {
			wait = untilPoll
		}
		if wait > 100*time.Millisecond {
			wait = 100 * time.Millisecond
		}
		n, err := p.ReadTimeout(buf, wait)
		if errors.Is(err, serial.ErrTimeout) {
			continue
		}
		if err != nil {
			return nil, err
		}
		pending = append(pending, buf[:n]...)
		frames, rest := parseUBXFrames(pending)
		pending = rest
		for _, f := range frames {
			if f.class == ubxClassCFG && f.id == ubxIDPRT && len(f.payload) == 20 && f.payload[0] == ubxUART1 {
				return f.payload, nil
			}
		}
	}
}

type ubxFrame struct {
	class   byte
	id      byte
	payload []byte
}

func makeUBX(class, id byte, payload []byte) []byte {
	b := make([]byte, 8+len(payload))
	b[0], b[1], b[2], b[3] = 0xb5, 0x62, class, id
	binary.LittleEndian.PutUint16(b[4:6], uint16(len(payload)))
	copy(b[6:], payload)
	var a, c byte
	for _, v := range b[2 : 6+len(payload)] {
		a += v
		c += a
	}
	b[len(b)-2], b[len(b)-1] = a, c
	return b
}

func parseUBXFrames(buf []byte) ([]ubxFrame, []byte) {
	var out []ubxFrame
	for {
		i := bytes.Index(buf, []byte{0xb5, 0x62})
		if i < 0 {
			if len(buf) != 0 && buf[len(buf)-1] == 0xb5 {
				return out, append([]byte(nil), buf[len(buf)-1])
			}
			return out, nil
		}
		buf = buf[i:]
		if len(buf) < 6 {
			return out, buf
		}
		n := int(binary.LittleEndian.Uint16(buf[4:6]))
		if n > 4096 {
			buf = buf[1:]
			continue
		}
		total := 8 + n
		if len(buf) < total {
			return out, buf
		}
		var a, c byte
		for _, v := range buf[2 : 6+n] {
			a += v
			c += a
		}
		if a != buf[6+n] || c != buf[7+n] {
			buf = buf[1:]
			continue
		}
		out = append(out, ubxFrame{
			class: buf[2], id: buf[3], payload: append([]byte(nil), buf[6:6+n]...),
		})
		buf = buf[total:]
	}
}
