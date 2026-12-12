//go:build linux

package cmd

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestLoginTerminalChild(t *testing.T) {
	if os.Getenv("BROLLY_TEST_LOGIN_TERMINAL") != "1" {
		return
	}
	cmd := &cobra.Command{}
	var password []byte
	var err error
	if os.Getenv("BROLLY_TEST_AUTH_TERMINAL") == "1" {
		password, err = readAuthPassword(cmd, false)
	} else {
		password, err = readLoginPassword(cmd, false)
	}
	defer clear(password)
	require.NoError(t, err)
	require.True(t, bytes.Equal(password, []byte("MOCK_PASSWORD")))
}

func TestLoginTerminal(t *testing.T) {
	for _, tc := range []struct {
		name         string
		signal       syscall.Signal
		auth         bool
		confirmation bool
	}{
		{name: "backspace"},
		{name: "interrupt", signal: syscall.SIGINT},
		{name: "auth backspace", auth: true, confirmation: true},
		{name: "auth interrupt password", auth: true, signal: syscall.SIGINT},
		{name: "auth terminate password", auth: true, signal: syscall.SIGTERM},
		{name: "auth interrupt confirmation", auth: true, confirmation: true, signal: syscall.SIGINT},
		{name: "auth terminate confirmation", auth: true, confirmation: true, signal: syscall.SIGTERM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
			require.NoError(t, err)
			t.Cleanup(func() { master.Close() })
			require.NoError(t, unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0))
			number, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
			require.NoError(t, err)
			slave, err := os.OpenFile("/dev/pts/"+strconv.Itoa(number), os.O_RDWR|unix.O_NOCTTY, 0)
			require.NoError(t, err)
			t.Cleanup(func() { slave.Close() })
			before, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
			require.NoError(t, err)
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLoginTerminalChild$")
			cmd.Env = append(os.Environ(), "BROLLY_TEST_LOGIN_TERMINAL=1")
			if tc.auth {
				cmd.Env = append(cmd.Env, "BROLLY_TEST_AUTH_TERMINAL=1")
			}
			cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
			require.NoError(t, cmd.Start())
			finished := make(chan error, 1)
			go func() { finished <- cmd.Wait() }()
			t.Cleanup(func() { _ = cmd.Process.Kill() })
			waitPrompt := func(prompt string) {
				t.Helper()
				deadline := time.Now().Add(5 * time.Second)
				var output []byte
				for !bytes.Contains(output, []byte(prompt)) && time.Now().Before(deadline) {
					output = append(output, readTerminalOutput(t, master, 100)...)
				}
				require.Contains(t, string(output), prompt)
				require.Eventually(t, func() bool {
					state, stateErr := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)

					return stateErr == nil && state.Lflag&unix.ECHO == 0
				}, time.Second, time.Millisecond)
			}
			waitPrompt("Password: ")
			if tc.confirmation {
				_, err = io.WriteString(master, "MOCK_PASSWORD\n")
				require.NoError(t, err)
				waitPrompt("Confirm password: ")
			}
			_, err = io.WriteString(master, "MOCK_PASSWORDX")
			require.NoError(t, err)
			assert.Empty(t, readTerminalOutput(t, master, 100), "password characters must not be echoed")
			input := []byte{before.Cc[unix.VERASE], '\n'}
			if tc.signal == syscall.SIGINT {
				input = []byte{3}
			}
			if tc.signal == syscall.SIGTERM {
				err = cmd.Process.Signal(tc.signal)
			} else {
				_, err = master.Write(input)
			}
			require.NoError(t, err)
			select {
			case err := <-finished:
				if tc.signal != 0 {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("password reader did not exit")
			}
			after, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
			require.NoError(t, err)
			assert.Equal(t, before, after, "password input must restore terminal settings")
		})
	}
}

func readTerminalOutput(t *testing.T, terminal *os.File, milliseconds int) []byte {
	t.Helper()
	var ready int
	var err error
	for {
		ready, err = unix.Poll([]unix.PollFd{{Fd: int32(terminal.Fd()), Events: unix.POLLIN}}, milliseconds)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	require.NoError(t, err)
	if ready == 0 {
		return nil
	}
	var buffer [1024]byte
	var n int
	for {
		n, err = terminal.Read(buffer[:])
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	require.NoError(t, err)

	return buffer[:n]
}
