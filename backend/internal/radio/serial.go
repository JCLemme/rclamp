package radio

import (
	"io"

	"go.bug.st/serial"
)

// OpenSerial opens the base station's USB CDC port. Baud is ignored by the S3's
// native USB (USB-Serial-JTAG) but the library still wants a value.
func OpenSerial(port string) (io.ReadWriteCloser, error) {
	p, err := serial.Open(port, &serial.Mode{BaudRate: 115200})
	if err != nil {
		return nil, err
	}
	return p, nil
}
