package main

// A tiny Redis client over loopback, one connection per command: HGET (the
// resolver of a beacon name), GET, SET with EX and SET XX KEEPTTL (shared
// reports). Standard library only. No key, token, id or value is ever logged
// or put in an error: errors are one of a few fixed kinds.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	redisDeadline = 300 * time.Millisecond // dial, write and read together
	redisMaxValue = 64                     // longest reply value (an address is shorter)
)

var (
	errRedisConnect = errors.New("cannot connect")
	errRedisTimeout = errors.New("timeout")
	errRedisReply   = errors.New("unexpected reply")
)

type redisClient struct {
	addr string

	mu      sync.Mutex
	lastErr string // the kind logged last; cleared by a good answer
}

// checkRedisAddr accepts host:port with a loopback IP or "localhost".
func checkRedisAddr(v string) error {
	host, port, err := net.SplitHostPort(v)
	if err != nil {
		return errors.New("not host:port")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return errors.New("invalid port")
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return errors.New("must be a loopback address")
	}
	return nil
}

// reply is one Redis answer: a status line ("+OK"), an integer, or a bulk
// string (null = the key does not exist).
type reply struct {
	kind byte // '+', ':' or '$'
	text string
	null bool
}

// call sends one command and reads one answer. A bulk longer than max, an
// error reply and anything unexpected are errors of fixed kinds. Nothing of
// the command or the answer is logged or put in an error.
func (c *redisClient) call(max int, args ...string) (reply, error) {
	dl := time.Now().Add(redisDeadline)
	conn, err := (&net.Dialer{Deadline: dl}).Dial("tcp", c.addr)
	if err != nil {
		return reply{}, errRedisConnect
	}
	defer conn.Close()
	conn.SetDeadline(dl)
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := io.WriteString(conn, b.String()); err != nil {
		return reply{}, redisErr(err)
	}
	br := bufio.NewReaderSize(conn, 128)
	line, err := br.ReadSlice('\n') // a longer line is bufio.ErrBufferFull: unexpected
	if err != nil {
		return reply{}, redisErr(err)
	}
	if len(line) < 4 || line[len(line)-2] != '\r' {
		return reply{}, errRedisReply
	}
	body := string(line[1 : len(line)-2])
	switch line[0] {
	case '+', ':':
		return reply{kind: line[0], text: body}, nil
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil || n < -1 || n > max {
			return reply{}, errRedisReply
		}
		if n == -1 {
			return reply{kind: '$', null: true}, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return reply{}, redisErr(err)
		}
		if buf[n] != '\r' || buf[n+1] != '\n' {
			return reply{}, errRedisReply
		}
		return reply{kind: '$', text: string(buf[:n])}, nil
	}
	return reply{}, errRedisReply // error reply or garbage
}

// note logs the kind of a failure once until the next good answer.
func (c *redisClient) note(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case err == nil:
		c.lastErr = ""
	case err.Error() != c.lastErr:
		c.lastErr = err.Error()
		log.Printf("redis: %v", err)
	}
}

// hget returns the value of the field, found = false for a null reply. Any
// other outcome is an error of a fixed kind.
func (c *redisClient) hget(key, field string) (val string, found bool, err error) {
	r, err := c.call(redisMaxValue, "HGET", key, field)
	c.note(err)
	if err == nil && r.kind != '$' {
		err = errRedisReply
	}
	if err != nil || r.null {
		return "", false, err
	}
	return r.text, true, nil
}

// get returns the string at key (at most max bytes), found = false for none.
func (c *redisClient) get(key string, max int) (val string, found bool, err error) {
	r, err := c.call(max, "GET", key)
	c.note(err)
	if err == nil && r.kind != '$' {
		err = errRedisReply
	}
	if err != nil || r.null {
		return "", false, err
	}
	return r.text, true, nil
}

// setEX stores val at key, to expire after ttl (whole seconds).
func (c *redisClient) setEX(key, val string, ttl time.Duration) error {
	r, err := c.call(8, "SET", key, val, "EX", strconv.Itoa(int(ttl/time.Second)))
	if err == nil && (r.kind != '+' || r.text != "OK") {
		err = errRedisReply
	}
	c.note(err)
	return err
}

// replaceKeepTTL replaces the value of an existing key and keeps its
// remaining lifetime (SET XX KEEPTTL: a key that has just expired is not
// created again, so nothing is left without an expiry). found = false when
// the key does not exist.
func (c *redisClient) replaceKeepTTL(key, val string) (found bool, err error) {
	r, err := c.call(8, "SET", key, val, "XX", "KEEPTTL")
	switch {
	case err != nil:
	case r.kind == '+' && r.text == "OK":
		found = true
	case r.kind == '$' && r.null:
	default:
		err = errRedisReply
	}
	c.note(err)
	return found, err
}

func redisErr(err error) error {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return errRedisTimeout
	}
	return errRedisReply
}

// ping reports whether Redis answers a command (the key cannot exist; a null
// reply is an answer). Nothing is logged.
func (c *redisClient) ping() bool {
	_, err := c.call(redisMaxValue, "HGET", "status:none", "x")
	return err == nil
}

// A value of a pipelined answer: a status or integer line, a bulk string or an
// array of these (SCAN, HGETALL); in an EXEC array also an error reply ('-').
type rvalue struct {
	kind byte // '+', ':', '$', '*' or '-' (only in an EXEC array, see pipelineTx)
	text string
	null bool
	arr  []rvalue
}

const (
	redisMaxArray = 100000 // longest array in an answer
	redisMaxDepth = 3
)

// pipeline sends all commands on one connection, then reads one answer for
// each. The deadline covers the whole exchange. A bulk longer than max, an
// array longer than redisMaxArray, an error reply and anything unexpected are
// errors of fixed kinds; nothing of a command or an answer is logged.
func (c *redisClient) pipeline(dl time.Duration, max int, cmds [][]string) ([]rvalue, error) {
	return c.pipelineMode(dl, max, cmds, false)
}

// pipelineTx is pipeline for MULTI/EXEC: an error reply that is an element of
// the EXEC array (one command of the transaction failed, the others ran) is an
// rvalue of kind '-' with no text, not an error of the whole exchange. An error
// reply anywhere else is still an error.
func (c *redisClient) pipelineTx(dl time.Duration, max int, cmds [][]string) ([]rvalue, error) {
	return c.pipelineMode(dl, max, cmds, true)
}

func (c *redisClient) pipelineMode(dl time.Duration, max int, cmds [][]string, errInArray bool) ([]rvalue, error) {
	end := time.Now().Add(dl)
	conn, err := (&net.Dialer{Deadline: end}).Dial("tcp", c.addr)
	if err != nil {
		c.note(errRedisConnect)
		return nil, errRedisConnect
	}
	defer conn.Close()
	conn.SetDeadline(end)
	bw := bufio.NewWriterSize(conn, 64<<10)
	for _, args := range cmds {
		fmt.Fprintf(bw, "*%d\r\n", len(args))
		for _, a := range args {
			fmt.Fprintf(bw, "$%d\r\n%s\r\n", len(a), a)
		}
	}
	if err := bw.Flush(); err != nil {
		err = redisErr(err)
		c.note(err)
		return nil, err
	}
	br := bufio.NewReaderSize(conn, 16<<10)
	out := make([]rvalue, 0, len(cmds))
	for range cmds {
		v, err := readRvalue(br, max, 0, errInArray)
		if err != nil {
			c.note(err)
			return nil, err
		}
		out = append(out, v)
	}
	c.note(nil)
	return out, nil
}

func readRvalue(br *bufio.Reader, max, depth int, errInArray bool) (rvalue, error) {
	line, err := br.ReadSlice('\n') // a longer line is bufio.ErrBufferFull: unexpected
	if err != nil {
		return rvalue{}, redisErr(err)
	}
	if len(line) < 4 || line[len(line)-2] != '\r' {
		return rvalue{}, errRedisReply
	}
	body := string(line[1 : len(line)-2])
	switch line[0] {
	case '+', ':':
		return rvalue{kind: line[0], text: body}, nil
	case '$':
		n, err := strconv.Atoi(body)
		if err != nil || n < -1 || n > max {
			return rvalue{}, errRedisReply
		}
		if n == -1 {
			return rvalue{kind: '$', null: true}, nil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return rvalue{}, redisErr(err)
		}
		if buf[n] != '\r' || buf[n+1] != '\n' {
			return rvalue{}, errRedisReply
		}
		return rvalue{kind: '$', text: string(buf[:n])}, nil
	case '-':
		if errInArray && depth > 0 { // the text of the error is dropped
			return rvalue{kind: '-'}, nil
		}
		return rvalue{}, errRedisReply
	case '*':
		n, err := strconv.Atoi(body)
		if err != nil || n < -1 || n > redisMaxArray || depth >= redisMaxDepth {
			return rvalue{}, errRedisReply
		}
		if n == -1 {
			return rvalue{kind: '*', null: true}, nil
		}
		v := rvalue{kind: '*', arr: make([]rvalue, 0, n)}
		for i := 0; i < n; i++ {
			e, err := readRvalue(br, max, depth+1, errInArray)
			if err != nil {
				return rvalue{}, err
			}
			v.arr = append(v.arr, e)
		}
		return v, nil
	}
	return rvalue{}, errRedisReply // error reply or garbage
}
