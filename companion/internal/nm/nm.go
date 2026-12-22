// Package nm implements Chrome's native messaging wire protocol: each message
// is a 4-byte little-endian length prefix followed by that many bytes of UTF-8
// JSON. Chrome closes stdin when the port disconnects, which surfaces as EOF.
package nm

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
)

// maxMessage guards against a corrupt or hostile length prefix. Chrome itself
// refuses to read anything larger than 1 MiB from a host.
const maxMessage = 1 << 20

var ErrTooLarge = errors.New("nm: message exceeds 1 MiB limit")

// Port is a bidirectional native-messaging channel over a pair of streams.
// Write is safe for concurrent use so background download goroutines can emit
// progress events while the read loop is blocked on the next request.
type Port struct {
	in  io.Reader
	out io.Writer
	mu  sync.Mutex
}

// Stdio returns the Port Chrome hands a native messaging host.
func Stdio() *Port {
	return &Port{in: os.Stdin, out: os.Stdout}
}

func New(in io.Reader, out io.Writer) *Port {
	return &Port{in: in, out: out}
}

// Read blocks for the next message and returns its raw JSON body. It returns
// io.EOF when Chrome disconnects, which callers should treat as a clean exit.
func (p *Port) Read() ([]byte, error) {
	var n uint32
	if err := binary.Read(p.in, binary.LittleEndian, &n); err != nil {
		return nil, err
	}
	if n > maxMessage {
		return nil, fmt.Errorf("%w: got %d bytes", ErrTooLarge, n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(p.in, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// Write marshals v and frames it. Messages over the limit are dropped with an
// error rather than written, since a partial frame would desynchronise the pipe
// and break every message after it.
func (p *Port) Write(v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(body) > maxMessage {
		return fmt.Errorf("%w: got %d bytes", ErrTooLarge, len(body))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := binary.Write(p.out, binary.LittleEndian, uint32(len(body))); err != nil {
		return err
	}
	if _, err := p.out.Write(body); err != nil {
		return err
	}
	if f, ok := p.out.(interface{ Sync() error }); ok {
		_ = f.Sync()
	}
	return nil
}
