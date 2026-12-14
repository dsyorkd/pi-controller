//go:build linux

package gpio

import (
	"context"
	"fmt"
	"time"

	"github.com/warthog618/go-gpiocdev"
)

// EnableInterrupt requests the line again with edge detection.
func (g *cdevGPIO) EnableInterrupt(pin int, eventType EventType, handler EventHandler) error {
	var edge gpiocdev.LineReqOption
	switch eventType {
	case EventRisingEdge:
		edge = gpiocdev.WithRisingEdge
	case EventFallingEdge:
		edge = gpiocdev.WithFallingEdge
	case EventBothEdges:
		edge = gpiocdev.WithBothEdges
	default:
		return fmt.Errorf("invalid event type: %s", eventType)
	}
	return g.rerequest(pin, edge, gpiocdev.WithEventHandler(func(e gpiocdev.LineEvent) {
		value, kind := Low, EventFallingEdge
		if e.Type == gpiocdev.LineEventRisingEdge {
			value, kind = High, EventRisingEdge
		}
		handler(Event{Pin: pin, Type: kind, Value: value, Timestamp: time.Now()})
	}))
}

// DisableInterrupt requests the line again without edge detection.
func (g *cdevGPIO) DisableInterrupt(pin int) error { return g.rerequest(pin) }

// rerequest replaces an input pin's line, keeping its pull and adding extra.
func (g *cdevGPIO) rerequest(pin int, extra ...gpiocdev.LineReqOption) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	l, err := g.line(pin)
	if err != nil {
		return err
	}
	if l.config.Direction != DirectionInput {
		return fmt.Errorf("pin %d must be configured as input for interrupts", pin)
	}
	config := l.config
	g.release(pin)
	return g.request(config, extra...)
}

// The event loop is the library's own; these exist to satisfy EventInterface.
func (g *cdevGPIO) StartEventLoop(context.Context) error { return nil }
func (g *cdevGPIO) StopEventLoop() error                 { return nil }

var errNoSPI, errNoI2C = fmt.Errorf("SPI is not implemented"), fmt.Errorf("I2C is not implemented")

func (g *cdevGPIO) SPITransfer(int, []byte) ([]byte, error)            { return nil, errNoSPI }
func (g *cdevGPIO) SPIWrite(int, []byte) error                         { return errNoSPI }
func (g *cdevGPIO) SPIRead(int, int) ([]byte, error)                   { return nil, errNoSPI }
func (g *cdevGPIO) I2CWrite(int, int, []byte) error                    { return errNoI2C }
func (g *cdevGPIO) I2CRead(int, int, int) ([]byte, error)              { return nil, errNoI2C }
func (g *cdevGPIO) I2CWriteRegister(int, int, int, []byte) error       { return errNoI2C }
func (g *cdevGPIO) I2CReadRegister(int, int, int, int) ([]byte, error) { return nil, errNoI2C }
