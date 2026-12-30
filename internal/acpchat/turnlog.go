package acpchat

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"

	"github.com/slimslenderslacks/work/internal/acpclient"
)

// TurnLog follows a session's stream.log to tell whether a turn is open: a
// recorded client prompt (acpclient.PromptRecordMethod) is open until the
// agent answers its request id with a stopReason or an error. The bridge
// does not rewrite ids, so two clients can use the same one; pending counts
// per id, and an answer closes one. It reads only what was appended since
// the last update, and starts over if the file shrinks.
type TurnLog struct {
	path    string
	off     int64
	partial []byte
	pending map[string]int // open prompts by request id
	ended   int            // prompt answers seen: turns that ended
}

// NewTurnLog returns a TurnLog following the stream.log at path.
func NewTurnLog(path string) *TurnLog {
	return &TurnLog{path: path, pending: map[string]int{}}
}

// Path is the stream.log the TurnLog follows.
func (l *TurnLog) Path() string { return l.path }

// Ended is the number of turn ends seen so far.
func (l *TurnLog) Ended() int { return l.ended }

// Open is the number of prompts recorded and not yet answered.
func (l *TurnLog) Open() int {
	n := 0
	for _, c := range l.pending {
		n += c
	}
	return n
}

// Busy reports whether the session is mid-turn, or has not finished its
// opening turn: no turn has ended yet, or one is open. Call Update first.
func (l *TurnLog) Busy() bool { return l.ended == 0 || l.Open() > 0 }

// SessionBusy reports whether the session whose stream.log is at path is
// busy by the rule of TurnLog.Busy. A log it cannot read counts as busy.
func SessionBusy(path string) bool {
	l := NewTurnLog(path)
	if err := l.Update(); err != nil {
		return true
	}
	return l.Busy()
}

// Update reads what was appended to the log since the last call.
func (l *TurnLog) Update() error {
	f, err := os.Open(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() < l.off {
		*l = TurnLog{path: l.path, pending: map[string]int{}}
	}
	if _, err := f.Seek(l.off, io.SeekStart); err != nil {
		return err
	}
	br := bufio.NewReader(f)
	for {
		chunk, err := br.ReadBytes('\n')
		l.off += int64(len(chunk))
		if len(chunk) > 0 {
			if chunk[len(chunk)-1] != '\n' {
				l.partial = append(l.partial, chunk...)
			} else {
				line := chunk
				if len(l.partial) > 0 {
					line = append(l.partial, chunk...)
					l.partial = nil
				}
				l.line(line)
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// line applies one stream.log line.
func (l *TurnLog) line(line []byte) {
	if bytes.Contains(line, []byte(acpclient.PromptRecordMethod)) {
		var rec struct {
			Method string `json:"method"`
			Params struct {
				Request struct {
					ID json.RawMessage `json:"id"`
				} `json:"request"`
			} `json:"params"`
		}
		if json.Unmarshal(line, &rec) == nil && rec.Method == acpclient.PromptRecordMethod && len(rec.Params.Request.ID) > 0 {
			l.pending[string(rec.Params.Request.ID)]++
			return
		}
	}
	var fr struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result *struct {
			StopReason string `json:"stopReason"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(line, &fr) != nil || len(fr.ID) == 0 || fr.Method != "" {
		return
	}
	id := string(fr.ID)
	switch {
	case fr.Result != nil && fr.Result.StopReason != "":
		// A prompt's answer, recorded or not (logs from before prompts were
		// recorded hold only the answers).
		l.ended++
	case len(fr.Error) > 0 && l.pending[id] > 0:
		l.ended++
	default:
		return
	}
	if l.pending[id] > 0 {
		l.pending[id]--
		if l.pending[id] == 0 {
			delete(l.pending, id)
		}
	}
}
