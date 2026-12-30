package screen

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/crgimenes/compterm/mterm"
	"github.com/crgimenes/compterm/protocol"
	"github.com/crgimenes/compterm/stream"
)

const (
	// maxQueued has to exceed the worst-case snapshot, which is queued whole:
	// 1000 history lines of truecolor cells reach about 13MB.
	maxQueued    = 16 << 20
	writeTimeout = 30 * time.Second
)

var errSlowClient = errors.New("client is too slow, queue is full")

// Screen broadcasts a single terminal to every attached client. It keeps an
// authoritative in-memory terminal emulator so new clients can be brought to
// the current state.
//
// mx guards Clients, Rows, and Columns. The emulator (mt) and the broadcast
// Stream are internally synchronized, so they are used without holding mx. The
// lock is never held while sending to a client.
type Screen struct {
	Columns int             `json:"columns"`
	Rows    int             `json:"rows"`
	Clients []*Client       `json:"-"`
	Stream  *stream.Stream  `json:"-"`
	mt      *mterm.Terminal `json:"-"`
	mx      sync.Mutex      `json:"-"`

	// writeMu serializes Write so the stateful stream filters are safe.
	writeMu sync.Mutex      `json:"-"`
	clip    clipboardFilter `json:"-"`
	clipBuf []byte          `json:"-"`
	sgr     sgrFilter       `json:"-"`
	sgrBuf  []byte          `json:"-"`
}

type Client struct {
	bs        *stream.Stream
	conn      *websocket.Conn
	SessionID string `json:"session_id"`
	outbuff   []byte
	mx        sync.Mutex
	done      chan struct{}
	closeOnce sync.Once
}

func New(rows, columns int) *Screen {
	s := &Screen{
		Columns: columns,
		Rows:    rows,
		Stream:  stream.New(),
		mt:      mterm.New(rows, columns),
	}

	go s.writeToAttachedClients()

	return s
}

// AttachClient attaches a client and brings it to the current screen state.
func (s *Screen) AttachClient(c *Client) {
	s.mx.Lock()
	if !slices.Contains(s.Clients, c) {
		s.Clients = append(s.Clients, c)
	}
	s.mx.Unlock()

	s.updateToCurrentState(c)
}

// size returns the current dimensions under the lock.
func (s *Screen) size() (rows, columns int) {
	s.mx.Lock()
	defer s.mx.Unlock()
	return s.Rows, s.Columns
}

// snapshotClients returns a copy of the attached clients so the lock is not
// held while sending.
func (s *Screen) snapshotClients() []*Client {
	s.mx.Lock()
	defer s.mx.Unlock()
	return slices.Clone(s.Clients)
}

// removeClients detaches the given clients in a single locked pass.
func (s *Screen) removeClients(dead []*Client) {
	s.mx.Lock()
	defer s.mx.Unlock()
	s.Clients = slices.DeleteFunc(s.Clients, func(c *Client) bool {
		return slices.Contains(dead, c)
	})
}

// broadcast sends a framed message to every attached client and detaches the
// ones that are closed or fail to receive it.
func (s *Screen) broadcast(prefix byte, p []byte) {
	var dead []*Client

	for _, c := range s.snapshotClients() {
		if c.IsClosed() {
			dead = append(dead, c)
			continue
		}
		if err := c.Send(prefix, p); err != nil {
			log.Printf("error writing to websocket: %s\r\n", err)
			c.Close()
			dead = append(dead, c)
		}
	}

	if len(dead) > 0 {
		s.removeClients(dead)
	}
}

func (s *Screen) writeToAttachedClients() {
	buf := make([]byte, protocol.BufferSize)
	carry := 0 // bytes of an incomplete trailing UTF-8 rune, held at buf's front
	for {
		n, err := s.Read(buf[carry:])
		if err != nil {
			if err == io.EOF {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			log.Printf("error reading from byte stream: %s\r\n", err)
		}

		total := carry + n
		// Never end a frame mid-rune: hold back an incomplete trailing UTF-8
		// sequence so every client receives whole characters (image ANSI, which
		// is dense with multibyte glyphs, would otherwise split into U+FFFD).
		good := completeRunePrefix(buf[:total])
		if good > 0 {
			s.broadcast(protocol.MSG, buf[:good])
		}
		carry = total - good
		copy(buf, buf[good:total])
	}
}

// completeRunePrefix returns the length of the longest prefix of b that ends on
// a UTF-8 rune boundary, excluding a trailing incomplete multibyte sequence.
func completeRunePrefix(b []byte) int {
	for i := len(b) - 1; i >= 0 && len(b)-i <= utf8.UTFMax; i-- {
		if !utf8.RuneStart(b[i]) {
			continue
		}
		if utf8.FullRune(b[i:]) {
			return len(b)
		}
		return i
	}
	return len(b)
}

// Write implements io.Writer. It strips the host's clipboard sequences (OSC 52)
// and normalizes colon-form color SGR to the semicolon form every xterm.js
// renders correctly, then feeds the cleaned bytes to both the emulator and the
// broadcast stream.
func (s *Screen) Write(p []byte) (n int, err error) {
	s.writeMu.Lock()
	s.clipBuf = s.clip.filter(s.clipBuf[:0], p)
	s.sgrBuf = s.sgr.filter(s.sgrBuf[:0], s.clipBuf)
	wasAlt := s.mt.AltScreenActive()
	_, _ = s.mt.Write(s.sgrBuf)
	_, _ = s.Stream.Write(s.sgrBuf)
	if wasAlt && !s.mt.AltScreenActive() {
		s.appendPrimaryRepaintLocked()
	}
	s.writeMu.Unlock()
	return len(p), nil
}

// appendPrimaryRepaintLocked replays the primary screen into the stream right
// after the host leaves the alternate screen. The host terminal restores its
// primary buffer from local memory, so those bytes never cross the wire; a
// viewer that cannot nest the switch (one already sitting on its own alternate
// screen, like msh's live app) would otherwise be left with a blank screen.
// A plain viewer just redraws what its own 1049l restored. Called with
// writeMu held, after the emulator has consumed the whole chunk, so the
// repaint reflects any output that followed the switch.
func (s *Screen) appendPrimaryRepaintLocked() {
	crows, ccolumns := s.CursorPos()
	m := append([]byte("\033[0;0H"), s.GetScreenAsANSI()...)
	m = append(m, s.mt.GetModesAsAnsi()...)
	m = fmt.Appendf(m, "\033[%d;%dH", crows+1, ccolumns+1)
	_, _ = s.Stream.Write(m)
}

func (s *Screen) updateToCurrentState(c *Client) {
	rows, columns := s.size()
	crows, ccolumns := s.CursorPos()

	_ = c.Send(protocol.RESIZE,
		fmt.Appendf(nil, "%d:%d", rows, columns))

	// History and screen print as one continuous stream: the history lines
	// scroll into the viewer's own scrollback and the final rows*columns
	// block is exactly the visible screen, so nothing is lost or duplicated
	// at the seam. When the host is on the alternate screen the viewer is
	// switched to its own alt screen between the two, so the primary buffer
	// keeps history+primary and leaving the alt screen restores it.
	m := fmt.Appendf(nil, "\033[8;%d;%dt\033[0;0H", rows, columns)
	m = append(m, s.GetHistoryAsANSI()...)
	if s.mt.AltScreenActive() {
		m = append(m, "\033[?1049h\033[0;0H"...)
	}
	m = append(m, s.GetScreenAsANSI()...)
	// Modes (e.g. tmux's scroll region) come after the content and before the
	// cursor position, which DECSTBM would otherwise reset.
	m = append(m, s.mt.GetModesAsAnsi()...)
	m = fmt.Appendf(m, "\033[%d;%dH", crows+1, ccolumns+1)

	s.sendSnapshot(c, m)
}

// sendSnapshot sends p in frames no larger than the protocol payload cap
// (history can exceed one frame), never splitting a UTF-8 rune across frames.
func (s *Screen) sendSnapshot(c *Client, p []byte) {
	const maxPayload = protocol.BufferSize - protocol.Overhead
	for len(p) > 0 {
		n := min(len(p), maxPayload)
		if n < len(p) {
			n = completeRunePrefix(p[:n])
		}
		if err := c.Send(protocol.MSG, p[:n]); err != nil {
			return
		}
		p = p[n:]
	}
}

func (s *Screen) Read(p []byte) (n int, err error) {
	return s.Stream.Read(p)
}

// Resize resizes the screen and notifies attached clients.
func (s *Screen) Resize(rows, columns int) {
	s.mx.Lock()
	if rows == s.Rows && columns == s.Columns {
		s.mx.Unlock()
		return
	}
	s.Rows = rows
	s.Columns = columns
	s.mt.Resize(rows, columns)
	s.mx.Unlock()

	_, _ = s.Write(fmt.Appendf(nil, "\033[8;%d;%dt", rows, columns))
	s.broadcast(protocol.RESIZE, fmt.Appendf(nil, "%d:%d", rows, columns))
}

// GetScreenAsANSI returns the current screen content as ANSI.
func (s *Screen) GetScreenAsANSI() []byte {
	return s.mt.GetScreenAsAnsi()
}

// GetHistoryAsANSI returns the lines above the visible screen as ANSI.
func (s *Screen) GetHistoryAsANSI() []byte {
	return s.mt.GetHistoryAsAnsi()
}

// CursorPos returns the cursor position.
func (s *Screen) CursorPos() (rows, columns int) {
	return s.mt.CursorPos()
}

func NewClient(conn *websocket.Conn) *Client {
	c := &Client{
		bs:      stream.New(),
		conn:    conn,
		outbuff: make([]byte, protocol.BufferSize),
		done:    make(chan struct{}),
	}

	go c.writeLoop()
	go c.rejectInput()

	return c
}

// Close skips the websocket close handshake: it can wait seconds on a stalled
// viewer, and broadcast calls Close while every other viewer waits.
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.bs.Close() // wakes writeLoop, which would otherwise block forever
		_ = c.conn.CloseNow()
	})
}

// IsClosed reports whether the client is closed.
func (c *Client) IsClosed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// Send frames a message and queues it to the client's stream.
func (c *Client) Send(prefix byte, p []byte) (err error) {
	c.mx.Lock()
	defer c.mx.Unlock()

	if c.bs.Len() > maxQueued {
		return errSlowClient
	}

	ln, err := protocol.Encode(c.outbuff, p, prefix)
	if err != nil {
		return err
	}

	n := 0
	for n < ln {
		n, err = c.bs.Write(c.outbuff[n:ln])
		if err != nil {
			return err
		}
	}

	return nil
}

// rejectInput enforces compterm's one-way contract. A viewer must never send
// anything to the host, so the connection is read only to detect disconnects
// and to drop any client that tries to send data.
func (c *Client) rejectInput() {
	for {
		select {
		case <-c.done:
			return
		default:
			_, _, err := c.conn.Read(context.Background())
			if err != nil {
				cs := websocket.CloseStatus(err)
				if cs != websocket.StatusNormalClosure &&
					cs != websocket.StatusGoingAway &&
					cs != -1 {
					log.Printf("error reading from websocket: %s\r\n", err)
				}
				c.Close()
				return
			}

			// The stream is one-way; a client that sends data is dropped.
			log.Printf("client %q sent data on a read-only connection; closing\r\n", c.SessionID)
			c.Close()
			return
		}
	}
}

// writeLoop drains the client stream to the websocket.
func (c *Client) writeLoop() {
	buff := make([]byte, protocol.BufferSize)
	for {
		select {
		case <-c.done:
			return
		default:
			n, err := c.bs.Read(buff)
			if err != nil {
				return
			}

			ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
			err = c.conn.Write(ctx, websocket.MessageBinary, buff[:n])
			cancel()
			if err != nil {
				cs := websocket.CloseStatus(err)
				if cs != websocket.StatusNormalClosure &&
					cs != websocket.StatusGoingAway &&
					cs != -1 {
					log.Printf("error writing to websocket: %s, %v\r\n", err, cs)
				}
				c.Close()
				return
			}
		}
	}
}
