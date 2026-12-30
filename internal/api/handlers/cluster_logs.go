package handlers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/dsyorkd/pi-controller/pkg/k8s"
)

const (
	// logFollowLimit ends a followed log after this long; the page reopens it if the user is still watching.
	logFollowLimit = 30 * time.Minute
	// logHeartbeat keeps proxies from closing a quiet stream.
	logHeartbeat = 15 * time.Second
	// maxLogLine cuts one very long line so a single record cannot fill memory.
	maxLogLine = 64 * 1024
	// maxLogStreams bounds how many followed logs the controller serves at once.
	maxLogStreams = 8
)

var logStreamSlots = make(chan struct{}, maxLogStreams)

// StreamLogs sends a pod's log as server-sent events: one `data:` line per log line, a `: ping` comment
// while it is quiet, and a final `event: end`. With follow=true it keeps going until the page closes it.
func (h *ClusterExplorerHandler) StreamLogs(c *gin.Context) {
	id, ok := h.clusterID(c)
	if !ok {
		return
	}
	ns, name, ok := podRef(c)
	if !ok {
		return
	}
	container := c.Query("container")
	if container != "" && !k8sNamePattern.MatchString(container) {
		badRequest(c, "Invalid container name")
		return
	}
	opts := k8s.LogStreamOptions{Tail: 200, Follow: c.Query("follow") == "true", Previous: c.Query("previous") == "true", Timestamps: c.Query("timestamps") == "true"}
	if v := c.Query("tail"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 || n > maxLogTail {
			badRequest(c, fmt.Sprintf("tail must be between 1 and %d", maxLogTail))
			return
		}
		opts.Tail = n
	}
	if opts.Follow && opts.Previous {
		badRequest(c, "A previous run's log is finished and cannot be followed")
		return
	}
	select {
	case logStreamSlots <- struct{}{}:
		defer func() { <-logStreamSlots }()
	default:
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too Many Requests", "message": "Too many logs are being followed right now. Close one and try again."})
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), logFollowLimit)
	defer cancel()
	stream, err := h.service.StreamLogs(ctx, id, ns, name, container, opts)
	if err != nil {
		h.fail(c, err, "Failed to read logs")
		return
	}
	defer stream.Close()
	sendLogEvents(ctx, c, stream)
}

// sendLogEvents copies lines from the stream to the response until it ends or the context does.
func sendLogEvents(ctx context.Context, c *gin.Context, stream io.Reader) {
	rc := http.NewResponseController(c.Writer)
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)

	lines := make(chan string)
	done := make(chan error, 1)
	go func() { done <- readLines(ctx, stream, lines) }()

	write := func(format string, args ...any) bool {
		// A followed log outlives the server's normal write timeout; each write gets its own short deadline.
		_ = rc.SetWriteDeadline(time.Now().Add(logHeartbeat * 2))
		if _, err := fmt.Fprintf(c.Writer, format, args...); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	ping := time.NewTicker(logHeartbeat)
	defer ping.Stop()
	for {
		select {
		case line := <-lines:
			if !write("data: %s\n\n", line) {
				return
			}
		case <-ping.C:
			if !write(": ping\n\n") {
				return
			}
		case err := <-done:
			reason := "closed"
			if errors.Is(err, context.DeadlineExceeded) {
				reason = "time-limit"
			}
			write("event: end\ndata: %s\n\n", reason)
			return
		case <-ctx.Done():
			write("event: end\ndata: closed\n\n")
			return
		}
	}
}

// readLines sends each line of r to out, cutting any line longer than maxLogLine without holding all of it.
// It stops when r ends (nil) or ctx does.
func readLines(ctx context.Context, r io.Reader, out chan<- string) error {
	br := bufio.NewReaderSize(r, 4096)
	for {
		line, err := readLine(br)
		if err == nil || line != "" { // blank lines are part of a log; only the end of the stream sends nothing
			select {
			case out <- line:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func readLine(br *bufio.Reader) (string, error) {
	var buf []byte
	for {
		chunk, more, err := br.ReadLine()
		if room := maxLogLine - len(buf); room > 0 {
			buf = append(buf, chunk[:min(room, len(chunk))]...)
		}
		if err != nil || !more {
			return string(buf), err
		}
	}
}
