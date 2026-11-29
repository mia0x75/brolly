//go:build !windows && !plan9

package log

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"log/syslog"
	"net"
	"os"
	"strings"
	"time"
)

const syslogTimeout = time.Second

type tcpSyslogWriter struct {
	conn     net.Conn
	fallback io.Writer
	hostname string
	tag      string
	facility syslog.Priority
}

func newTCPSyslogWriter(cfg SyslogConfig, facility syslog.Priority) (syslogTransport, error) {
	dialer := net.Dialer{Timeout: syslogTimeout}
	conn, err := dialer.DialContext(context.TODO(), cfg.Network, cfg.Address)
	if err != nil {
		return nil, fmt.Errorf("can't connect to syslog: %w", err)
	}
	hostname, _ := os.Hostname()
	tag := cfg.Tag
	if tag == "" {
		tag = os.Args[0]
	}

	return &tcpSyslogWriter{conn: conn, fallback: os.Stderr, hostname: hostname, tag: tag, facility: facility}, nil
}

func (w *tcpSyslogWriter) closeSyslog() error {
	if w.conn != nil {
		return w.conn.Close()
	}

	return nil
}

func (w *tcpSyslogWriter) writeRecord(level slog.Level, line []byte) error {
	if w.conn == nil {
		_, err := w.fallback.Write(line)

		return err
	}
	err := w.conn.SetWriteDeadline(time.Now().Add(syslogTimeout))
	if err == nil {
		for message := range strings.SplitSeq(strings.TrimRight(string(line), "\n"), "\n") {
			_, err = fmt.Fprintf(w.conn, "<%d>%s %s %s[%d]: %s\n", w.facility|syslogSeverity(level),
				time.Now().Format(time.RFC3339), w.hostname, w.tag, os.Getpid(), message)
			if err != nil {
				break
			}
		}
	}
	if err != nil {
		// Stay on stderr until reconfigured so a failed collector cannot stall every DNS request.
		closeErr := w.conn.Close()
		w.conn = nil
		_, reportErr := fmt.Fprintf(w.fallback, "can't log to syslog, using stderr instead: %v\n", err)
		_, writeErr := w.fallback.Write(line)

		return errors.Join(err, closeErr, reportErr, writeErr)
	}

	return nil
}
