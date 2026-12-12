package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/mia0x75/brolly/auth"
	"github.com/mia0x75/brolly/config"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const (
	loginResponseLimit        = 16 * 1024
	jsonControlCharacterLimit = 0x20
	jsonMaxBytesPerInputByte  = 6
	loginRequestBodyFixedSize = len(`{"username":"","password":""}`)
	loginRequestBodyCapacity  = loginRequestBodyFixedSize +
		jsonMaxBytesPerInputByte*(config.MaxUsernameBytes+auth.MaxPasswordBytes)
)

type managementSessionKey struct{}

type managementSession struct {
	client *managementClient
	token  string
}

func configureManagementCommand(cmd *cobra.Command) {
	cmd.PersistentFlags().Bool("password-stdin", false, "read one login password line from stdin instead of prompting")
	wrapManagementRun(cmd)
}

func wrapManagementRun(cmd *cobra.Command) {
	if run := cmd.RunE; run != nil {
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			defer func() {
				if session, ok := cmd.Context().Value(managementSessionKey{}).(*managementSession); ok {
					session.logout(cmd.Context(), cmd.ErrOrStderr())
				}
			}()

			return run(cmd, args)
		}
	}
	for _, child := range cmd.Commands() {
		wrapManagementRun(child)
	}
}

func (s *managementSession) logout(ctx context.Context, output io.Writer) {
	defer func() { s.token = "" }()
	if s.token == "" || s.client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), apiRequestTimeout)
	defer cancel()
	if err := s.client.logout(ctx); err != nil {
		fmt.Fprintln(output, "could not revoke management session:", err)
	}
}

func initManagementPreRun(cmd *cobra.Command, _ []string) error {
	session := &managementSession{}
	cmd.SetContext(context.WithValue(cmd.Context(), managementSessionKey{}, session))
	cfg, err := initializeConfig(cmd)
	if err != nil {
		return err
	}
	if err := ensureLocalManagementHost(apiHost); err != nil {
		return err
	}
	if cfg.Auth.Username == "" {
		return nil
	}
	if err := cmd.Context().Err(); err != nil {
		return err
	}
	fromStdin, err := cmd.Flags().GetBool("password-stdin")
	if err != nil {
		return err
	}
	password, err := readLoginPassword(cmd, fromStdin)
	defer clear(password)
	if err != nil {
		return err
	}
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	session.token, err = client.login(cmd.Context(), cfg.Auth.Username, password)
	session.client = client

	return err
}

func ensureLocalManagementHost(host string) error {
	if strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback() {
		return nil
	}

	return errors.New("management commands require localhost or a loopback IP address")
}

func readLoginPassword(cmd *cobra.Command, fromStdin bool) ([]byte, error) {
	var password []byte
	var err error
	if fromStdin {
		password, err = readAuthPassword(cmd, true)
	} else {
		input, ok := cmd.InOrStdin().(*os.File)
		if !ok || !term.IsTerminal(int(input.Fd())) {
			return nil, errors.New("interactive password input requires a terminal; use --password-stdin for automation")
		}
		password, err = promptLoginPassword(cmd.ErrOrStderr(), func() ([]byte, error) {
			return readTerminalLoginPassword(input)
		})
	}
	if err == nil {
		err = validateLoginPassword(password)
	}
	if err != nil {
		clear(password)

		return nil, err
	}

	return password, nil
}

func validateLoginPassword(password []byte) error {
	if len(password) == 0 || len(password) > auth.MaxPasswordBytes {
		return errors.New("password must contain between 1 and 1024 bytes")
	}
	if !utf8.Valid(password) {
		return errors.New("password must be valid UTF-8")
	}
	if bytes.ContainsAny(password, "\r\n") {
		return errors.New("password requires one line")
	}

	return nil
}

func readTerminalLoginPassword(input *os.File) ([]byte, error) {
	fd := int(input.Fd())
	state, err := term.GetState(fd)
	if err != nil {
		return nil, err
	}
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case interruption := <-interrupts:
			_ = term.Restore(fd, state)
			signal.Stop(interrupts)
			signal.Reset(interruption)
			process, err := os.FindProcess(os.Getpid())
			if err == nil {
				_ = process.Signal(interruption)
			}
		case <-done:
		}
	}()
	defer func() {
		signal.Stop(interrupts)
		close(done)
		<-stopped
	}()

	return term.ReadPassword(fd)
}

func promptLoginPassword(output io.Writer, read func() ([]byte, error)) ([]byte, error) {
	if _, err := fmt.Fprint(output, "Password: "); err != nil {
		return nil, err
	}
	password, err := read()
	_, writeErr := fmt.Fprintln(output)
	if err == nil {
		err = writeErr
	}
	if err != nil {
		clear(password)

		return nil, err
	}

	return password, nil
}

func (c *managementClient) login(ctx context.Context, username string, password []byte) (string, error) {
	body := make([]byte, 0, loginRequestBodyCapacity)
	body = append(body, `{"username":`...)
	body = appendJSONString(body, []byte(username))
	body = append(body, `,"password":`...)
	body = appendJSONString(body, password)
	body = append(body, '}')
	defer clear(body)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/login", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("can't create login request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.httpClient.Do(request)
	if err != nil {
		return "", fmt.Errorf("can't log in: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("login failed: HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, loginResponseLimit+1))
	defer clear(data)
	if err != nil {
		return "", errors.New("can't read login response")
	}
	if len(data) > loginResponseLimit {
		return "", errors.New("login response is too large")
	}
	var result struct {
		Token string `json:"token"`
	}
	if json.Unmarshal(data, &result) != nil || strings.TrimSpace(result.Token) == "" {
		return "", errors.New("invalid login response: expected a nonempty token")
	}

	return result.Token, nil
}

func (c *managementClient) logout(ctx context.Context) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/logout", nil)
	if err != nil {
		return fmt.Errorf("can't create logout request: %w", err)
	}
	if err := authorizeAPIRequest(ctx, request); err != nil {
		return err
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("can't log out: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("logout failed: HTTP %d", response.StatusCode)
	}

	return nil
}

func appendJSONString(dst, value []byte) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	for _, b := range value {
		switch {
		case b == '"' || b == '\\':
			dst = append(dst, '\\', b)
		case b < jsonControlCharacterLimit:
			dst = append(dst, '\\', 'u', '0', '0', hex[b>>4], hex[b&0x0f])
		default:
			dst = append(dst, b)
		}
	}

	return append(dst, '"')
}
