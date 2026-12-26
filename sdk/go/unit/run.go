// The newline-delimited JSON loop used in both exec and serve mode.
package unit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sync"
)

// Run serves the registered units until stdin closes. Harnest's generated
// entry point calls it. Exec and serve mode share this loop: in exec mode
// Harnest sends one request and closes stdin after the answer.
func Run(units ...Registration) {
	RunWith(nil, units...)
}

// serve answers newline-delimited requests concurrently until stdin closes,
// routing replies to calls back into Harnest.
func serve(d *dispatcher, in io.Reader, out io.Writer) error {
	reader := bufio.NewReaderSize(in, 64<<10)
	writer := &lockedWriter{out: out}
	d.host = newHostClient(writer)
	var pending sync.WaitGroup
	defer pending.Wait()
	for {
		line, err := reader.ReadBytes('\n')
		if reply, id := replyOf(line); reply != nil {
			d.host.deliver(id, reply)
		} else if len(bytes.TrimSpace(line)) > 0 {
			pending.Add(1)
			go func(raw []byte) {
				defer pending.Done()
				// A failed write means Harnest went away; the next read ends the loop.
				_ = writer.write(d.handle(raw))
			}(line)
		}
		if errors.Is(err, io.EOF) {
			// Cancel in-flight reverse host calls so waiting handlers exit instead of deadlocking.
			d.host.cancelAll("stdin closed before host reply arrived")
			return nil
		}
		if err != nil {
			// Unblock pending reverse calls if stdin fails with an unexpected I/O error.
			d.host.cancelAll("stdin read failed before host reply arrived: " + err.Error())
			return err
		}
	}
}

// lockedWriter keeps concurrent responses from interleaving on stdout.
type lockedWriter struct {
	mu  sync.Mutex
	out io.Writer
}

func (w *lockedWriter) write(value response) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return writeResponse(w.out, value)
}

func (w *lockedWriter) writeJSON(value any) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, err = w.out.Write(append(encoded, '\n'))
	return err
}

// replyOf returns the reply body and request id when line answers a call back
// into Harnest, or nil for an ordinary request.
func replyOf(line []byte) (json.RawMessage, string) {
	if !bytes.Contains(line, []byte(`"reply"`)) {
		return nil, ""
	}
	var envelope struct {
		ID    string          `json:"id"`
		Reply json.RawMessage `json:"reply"`
	}
	if json.Unmarshal(line, &envelope) != nil || len(envelope.Reply) == 0 {
		return nil, ""
	}
	return envelope.Reply, envelope.ID
}

func writeResponse(out io.Writer, value response) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		encoded, _ = json.Marshal(failedResponse(value.ID, err, false))
	}
	_, err = out.Write(append(encoded, '\n'))
	return err
}
