// Package worker implements the execution worker and its local IPC.
//
// The API process connects to the worker's Unix socket, one connection per
// job. Messages are newline-delimited JSON objects with a bounded size.
// There is no generic command method: the worker only executes structured
// requests for registered providers, validated against its own config.
package worker

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"

	"github.com/msabawellis/go-ai-agent/internal/agent"
)

// Message types.
const (
	MsgExecute        = "execute"         // API -> worker
	MsgCancel         = "cancel"          // API -> worker
	MsgHealth         = "health"          // API -> worker
	MsgSessionAck     = "session_ack"     // API -> worker
	MsgSessionStarted = "session_started" // worker -> API
	MsgResult         = "result"          // worker -> API
	MsgHealthResult   = "health_result"   // worker -> API
	MsgError          = "error"           // worker -> API
)

// Size caps for a single message.
const (
	MaxRequestMessageBytes  = 8 << 20
	MaxResponseMessageBytes = 96 << 20
)

// Message is the single IPC envelope.
type Message struct {
	Type            string                  `json:"type"`
	Provider        string                  `json:"provider,omitempty"`
	Request         *agent.ExecutionRequest `json:"request,omitempty"`
	NativeSessionID string                  `json:"native_session_id,omitempty"`
	Result          *agent.ExecutionResult  `json:"result,omitempty"`
	OK              bool                    `json:"ok,omitempty"`
	Error           string                  `json:"error,omitempty"`
}

// ErrMessageTooLarge is returned when a peer exceeds the size cap.
var ErrMessageTooLarge = errors.New("ipc message exceeds size limit")

// codec reads and writes framed messages on one connection.
type codec struct {
	conn net.Conn
	r    *bufio.Reader
	max  int
	wmu  sync.Mutex
}

func newCodec(c net.Conn, maxRead int) *codec {
	return &codec{conn: c, r: bufio.NewReaderSize(c, 64*1024), max: maxRead}
}

func (c *codec) read() (Message, error) {
	var buf []byte
	for {
		chunk, err := c.r.ReadSlice('\n')
		if len(buf)+len(chunk) > c.max {
			return Message{}, ErrMessageTooLarge
		}
		buf = append(buf, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(buf) > 0 {
				return Message{}, io.ErrUnexpectedEOF
			}
			return Message{}, err
		}
		break
	}
	var m Message
	dec := json.NewDecoder(bytesReader(buf))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Message{}, errors.New("malformed ipc message")
	}
	if m.Type == "" {
		return Message{}, errors.New("ipc message without type")
	}
	return m, nil
}

func (c *codec) write(m Message) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.conn.Write(b)
	return err
}
