package docker

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
)

// maxLineBytes caps a single log line; the rest is dropped.
const maxLineBytes = 16 << 10

type LogLine struct {
	Stream string `json:"stream"` // stdout or stderr
	Time   string `json:"time,omitempty"`
	Text   string `json:"text"`
}

// readLogs decodes a Docker logs body. Without a TTY the body is multiplexed:
// frames of an 8-byte header (stream type, 3 zero bytes, big-endian length)
// followed by the payload. With a TTY it is the raw output, all stdout.
// At most maxBytes of the body is read; truncated reports whether it was cut.
func readLogs(body io.Reader, tty bool, maxBytes int64) (lines []LogLine, truncated bool, err error) {
	lr := &io.LimitedReader{R: body, N: maxBytes + 1}
	var pending [3]bytes.Buffer // indexed by stream type: 1 stdout, 2 stderr
	emit := func(stream int, data []byte) {
		buf := &pending[stream]
		buf.Write(data)
		for {
			i := bytes.IndexByte(buf.Bytes(), '\n')
			if i < 0 {
				break
			}
			lines = append(lines, makeLine(stream, buf.Next(i+1)))
		}
		if buf.Len() > maxLineBytes { // a huge line without newline: flush what we have
			lines = append(lines, makeLine(stream, buf.Next(buf.Len())))
		}
	}

	if tty {
		data, rerr := io.ReadAll(lr)
		if rerr != nil {
			return nil, false, rerr
		}
		if int64(len(data)) > maxBytes {
			data, truncated = data[:maxBytes], true
		}
		emit(1, data)
	} else {
		var hdr [8]byte
		for {
			if _, rerr := io.ReadFull(lr, hdr[:]); rerr != nil {
				if errors.Is(rerr, io.EOF) {
					break
				}
				if errors.Is(rerr, io.ErrUnexpectedEOF) {
					truncated = lr.N <= 0
					break
				}
				return nil, false, rerr
			}
			stream := int(hdr[0])
			if stream != 1 && stream != 2 {
				stream = 1 // stdin (0) or anything unexpected: show as stdout
			}
			size := int64(binary.BigEndian.Uint32(hdr[4:]))
			payload := make([]byte, min(size, lr.N))
			n, rerr := io.ReadFull(lr, payload)
			emit(stream, payload[:n])
			if rerr != nil || int64(n) < size {
				truncated = true
				break
			}
		}
		if lr.N <= 0 {
			truncated = true
		}
	}
	for s := 1; s <= 2; s++ {
		if pending[s].Len() > 0 {
			lines = append(lines, makeLine(s, pending[s].Bytes()))
		}
	}
	return lines, truncated, nil
}

func makeLine(stream int, b []byte) LogLine {
	text := strings.TrimRight(string(b), "\r\n")
	if len(text) > maxLineBytes {
		text = text[:maxLineBytes]
	}
	l := LogLine{Stream: "stdout", Text: text}
	if stream == 2 {
		l.Stream = "stderr"
	}
	// With timestamps=1 every line starts with an RFC 3339 timestamp and a space.
	if ts, rest, ok := strings.Cut(text, " "); ok && len(ts) >= 20 && ts[4] == '-' && ts[10] == 'T' {
		l.Time, l.Text = ts, rest
	}
	return l
}
