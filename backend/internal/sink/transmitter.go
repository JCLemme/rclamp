package sink

import (
	"context"
	"fmt"
	"io"
	"log/slog"

	"arclamp/internal/state"
)

// TransmitterSink routes the relay comparison (brightness >= 128 -> on) over a
// Transmitter driver. The real encoding is unknown; the stub just logs bytes.
// A real driver swaps Transmitter without changing anything else.
type TransmitterSink struct {
	tx     Transmitter
	logger *slog.Logger
}

// NewTransmitterSink wraps a Transmitter driver.
func NewTransmitterSink(tx Transmitter, logger *slog.Logger) *TransmitterSink {
	return &TransmitterSink{tx: tx, logger: logger}
}

func (s *TransmitterSink) Name() string { return "transmitter" }

func (s *TransmitterSink) Run(ctx context.Context, in <-chan *state.State) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case st, ok := <-in:
			if !ok {
				return nil
			}
			msg := encodeRelay(st)
			if err := s.tx.Write(ctx, msg); err != nil {
				s.logger.Warn("transmitter write", "err", err)
			}
		}
	}
}

// encodeRelay maps each light/channel to one 8-bit byte. Stub payload.
func encodeRelay(st *state.State) []byte {
	var buf []byte
	for _, ls := range st.Lights {
		buf = append(buf, byte(ls.ID))
		for _, name := range sortedChannels(ls.Channels) {
			buf = append(buf, ls.Channels[name])
		}
	}
	return buf
}

func sortedChannels(m map[string]uint8) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	// deterministic order
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j] < names[j-1]; j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
	return names
}

// LogTransmitter is a stub driver that prints each frame (§9).
type LogTransmitter struct{ W io.Writer }

func (l *LogTransmitter) Write(ctx context.Context, msg []byte) error {
	_, err := fmt.Fprintf(l.W, "tx %d bytes: %x\n", len(msg), msg)
	return err
}
