package refclock

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/ptudor/carillon-time/internal/clock"
	"github.com/ptudor/carillon-time/internal/serial"
)

type fakeUBloxPort struct {
	hostBaud     int
	receiverBaud int
	config       []byte
	rx           [][]byte
	setBauds     []int
	sets         [][]byte
	polls        int
}

func (p *fakeUBloxPort) ReadTimeout(buf []byte, timeout time.Duration) (int, error) {
	if len(p.rx) == 0 {
		time.Sleep(min(timeout, 50*time.Microsecond))
		return 0, serial.ErrTimeout
	}
	b := p.rx[0]
	p.rx = p.rx[1:]
	return copy(buf, b), nil
}

func (p *fakeUBloxPort) WriteAll(b []byte, _ time.Duration) error {
	frames, _ := parseUBXFrames(b)
	if p.hostBaud != p.receiverBaud || len(frames) != 1 {
		return nil
	}
	f := frames[0]
	if f.class != ubxClassCFG || f.id != ubxIDPRT {
		return nil
	}
	switch len(f.payload) {
	case 1:
		if f.payload[0] == ubxUART1 {
			p.polls++
			p.rx = append(p.rx, makeUBX(ubxClassCFG, ubxIDPRT, p.config))
		}
	case 20:
		p.sets = append(p.sets, append([]byte(nil), f.payload...))
		p.config = append(p.config[:0], f.payload...)
		p.receiverBaud = int(binary.LittleEndian.Uint32(p.config[8:12]))
	}
	return nil
}

func (p *fakeUBloxPort) SetNMEABaud(baud int) error {
	p.hostBaud = baud
	p.setBauds = append(p.setBauds, baud)
	return nil
}

func (p *fakeUBloxPort) Close() error { return nil }

func ubloxConfig(baud int) []byte {
	b := []byte{1, 0, 0x34, 0x12, 0xc0, 8, 0, 0, 0, 0, 0, 0, 7, 0, 3, 0, 2, 0, 0, 0}
	binary.LittleEndian.PutUint32(b[8:12], uint32(baud))
	return b
}

func fastUBloxTiming() ubloxTiming {
	return ubloxTiming{
		desiredProbe: 500 * time.Microsecond,
		defaultProbe: 5 * time.Millisecond,
		verify:       5 * time.Millisecond,
		retry:        100 * time.Microsecond,
	}
}

func TestConfigureUBloxBaudLeavesDesiredReceiverUntouched(t *testing.T) {
	cfg := ubloxConfig(38400)
	p := &fakeUBloxPort{hostBaud: 38400, receiverBaud: 38400, config: append([]byte(nil), cfg...)}
	changed, err := configureUBloxBaud(p, 9600, 38400, fastUBloxTiming())
	if err != nil {
		t.Fatal(err)
	}
	if changed || len(p.sets) != 0 || len(p.setBauds) != 0 || !bytes.Equal(p.config, cfg) {
		t.Fatalf("desired receiver was changed: changed=%v sets=%x bauds=%v config=%x", changed, p.sets, p.setBauds, p.config)
	}
}

func TestConfigureUBloxBaudPreservesUARTConfiguration(t *testing.T) {
	original := ubloxConfig(9600)
	p := &fakeUBloxPort{hostBaud: 38400, receiverBaud: 9600, config: append([]byte(nil), original...)}
	changed, err := configureUBloxBaud(p, 9600, 38400, fastUBloxTiming())
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("cold-start receiver was not changed")
	}
	if len(p.sets) != 1 || len(p.setBauds) != 2 || p.setBauds[0] != 9600 || p.setBauds[1] != 38400 {
		t.Fatalf("transition: sets=%d bauds=%v", len(p.sets), p.setBauds)
	}
	want := append([]byte(nil), original...)
	binary.LittleEndian.PutUint32(want[8:12], 38400)
	if !bytes.Equal(p.sets[0], want) || !bytes.Equal(p.config, want) {
		t.Fatalf("configuration not preserved: original=%x set=%x final=%x", original, p.sets[0], p.config)
	}
}

func TestNMEAUBloxConfigValidation(t *testing.T) {
	clk := clock.NewFake(time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC))
	base := NMEAConfig{Name: "gps", Device: "/dev/null", Baud: 38400, Receiver: "ublox", DefaultBaud: 9600}
	if err := defaultAndValidateNMEA(&base, clk); err != nil {
		t.Fatalf("valid u-blox config: %v", err)
	}
	for _, tc := range []struct {
		name string
		edit func(*NMEAConfig)
	}{
		{"default without receiver", func(c *NMEAConfig) { c.Receiver = "" }},
		{"receiver without default", func(c *NMEAConfig) { c.DefaultBaud = 0 }},
		{"same rates", func(c *NMEAConfig) { c.DefaultBaud = c.Baud }},
		{"unknown receiver", func(c *NMEAConfig) { c.Receiver = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.edit(&cfg)
			if err := defaultAndValidateNMEA(&cfg, clk); err == nil {
				t.Fatalf("invalid config accepted: %+v", cfg)
			}
		})
	}
}
