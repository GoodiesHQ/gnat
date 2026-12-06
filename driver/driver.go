package driver

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/goodieshq/gnat/device"
	"github.com/goodieshq/gnat/utils"
)

// Profile defines the minimal configuration that differentiates one driver from another.
type Profile struct {
	// UserPrompt matches the user-mode prompt. nil for devices that have no user exec mode
	UserPrompt *regexp.Regexp

	// PrivPrompt matches the privileged-mode prompt. Required.
	PrivPrompt *regexp.Regexp

	// EnableCmd is the command to enter privileged mode.
	// Only executed if UserPrompt is non-nil and the initial prompt matched it.
	EnableCmd string

	// PasswordPrompt matches the enable-password prompt (e.g. "Password: ").
	// When non-nil and matched after sending EnableCmd, the value of
	// Settings.EnablePassword is sent as the response.
	PasswordPrompt *regexp.Regexp

	// DisablePaging is the command to disable paginated output.
	// Leave empty if the device does not paginate.
	DisablePaging string

	// EchoBeforePrompt allows the echoed command and prompt to share a line
	// after terminal cursor sequences have been stripped.
	EchoBeforePrompt bool

	// Errors contains patterns that indicate a device-side error in command output
	Errors []*regexp.Regexp
}

// Driver implements device.Device for any switch described by a Profile.
// Each Driver must have exclusive use of its Connection.
type Driver struct {
	device.Settings
	Profile Profile

	mu      sync.Mutex
	prompt  []byte
	retired bool
}

func (d *Driver) defaultTimeout() time.Duration {
	if d.Timeout > 0 {
		return d.Timeout
	}
	return device.DefaultTimeout
}

// promptLine returns the final line and its start offset in normalized output.
func promptLine(output []byte) ([]byte, int) {
	start := bytes.LastIndexByte(output, '\n') + 1
	return bytes.TrimRight(output[start:], " \t"), start
}

// matchesPrompt is used only while discovering a prompt during initialization.
func matchesPrompt(pattern *regexp.Regexp, output []byte) bool {
	if pattern == nil {
		return false
	}
	line, _ := promptLine(output)
	match := pattern.FindIndex(line)
	return match != nil && match[0] == 0 && match[1] == len(line)
}

// Cmd sends a command and returns sanitized output with error detection.
// Initialize must succeed before calling Cmd. Commands must return to the
// prompt learned during initialization. Pass timeout=0 to use the configured default.
func (d *Driver) Cmd(ctx context.Context, timeout time.Duration, command string) (*device.Result, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cmd(ctx, timeout, command)
}

// cmd requires mu to be held.
func (d *Driver) cmd(ctx context.Context, timeout time.Duration, command string) (*device.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.retired {
		return nil, fmt.Errorf("device session is unusable; reconnect")
	}

	if len(d.prompt) == 0 {
		return nil, fmt.Errorf("device prompt is unknown; call Initialize before Cmd")
	}
	if timeout == 0 {
		timeout = d.defaultTimeout()
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var echoAndPrompt []byte
	if d.Profile.EchoBeforePrompt {
		echoAndPrompt = []byte(command + string(d.prompt))
	}
	if err := d.send(ctx, []byte(command+"\n")); err != nil {
		d.retire()
		return nil, fmt.Errorf("send %q: %w", command, err)
	}
	raw, err := d.Connection.ReadUntilFunc(ctx, timeout, func(b []byte) bool {
		line, _ := promptLine(b)
		return bytes.Equal(line, d.prompt) ||
			(len(echoAndPrompt) > 0 && bytes.Equal(line, echoAndPrompt))
	})
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		d.retire()
		return nil, fmt.Errorf("read after %q: %w", command, err)
	}

	normalized := utils.NormalizeLineEndings(utils.StripANSI(raw))
	_, promptStart := promptLine(normalized)
	output := strings.TrimSuffix(string(normalized[:promptStart]), "\n")
	firstLine, rest, _ := strings.Cut(output, "\n")
	if firstLine == command {
		output = rest
	}

	result := &device.Result{Command: command, Output: output}
	for _, pat := range d.Profile.Errors {
		if m := pat.FindString(output); m != "" {
			result.Failed = true
			result.FailMsg = strings.TrimSpace(m)
			return result, nil
		}
	}
	return result, nil
}

// Initialize wakes the device, auto-detects whether enable is needed, then
// disables paging. Enable is only run if UserPrompt is set and the device
// responded with the user-exec prompt — if it came up in privileged mode
// already, the enable step is skipped automatically.
//
// If the device prompts for a password after the enable command, and
// Settings.EnablePassword is set, it is sent automatically. If
// EnablePassword is nil an empty string is sent (covers devices that accept
// a blank enable password).
func (d *Driver) Initialize(ctx context.Context) (err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.retired {
		return fmt.Errorf("device session is unusable; reconnect")
	}
	ctx, cancel := context.WithTimeout(ctx, d.defaultTimeout())
	defer cancel()

	d.prompt = nil
	defer func() {
		if err != nil {
			d.retire()
		}
	}()
	if err := d.send(ctx, []byte("\n")); err != nil {
		return fmt.Errorf("initialize wake: %w", err)
	}
	raw, err := d.Connection.ReadUntilFunc(ctx, d.defaultTimeout(), func(b []byte) bool {
		return matchesPrompt(d.Profile.PrivPrompt, b) || matchesPrompt(d.Profile.UserPrompt, b)
	})
	if err != nil {
		return fmt.Errorf("initialize prompt: %w", err)
	}
	normalized := utils.NormalizeLineEndings(utils.StripANSI(raw))
	if d.Profile.EnableCmd != "" && matchesPrompt(d.Profile.UserPrompt, normalized) {
		if err := d.send(ctx, []byte(d.Profile.EnableCmd+"\n")); err != nil {
			return fmt.Errorf("enable send: %w", err)
		}
		// Read until either the priv prompt or a password prompt.
		raw, err = d.Connection.ReadUntilFunc(ctx, d.defaultTimeout(), func(b []byte) bool {
			return matchesPrompt(d.Profile.PrivPrompt, b) || matchesPrompt(d.Profile.PasswordPrompt, b)
		})
		if err != nil {
			return fmt.Errorf("enable: %w", err)
		}
		// If we stopped at a password prompt, send the enable password.
		normalized = utils.NormalizeLineEndings(utils.StripANSI(raw))
		if matchesPrompt(d.Profile.PasswordPrompt, normalized) {
			pwd := ""
			if d.Settings.EnablePassword != nil {
				pwd = *d.Settings.EnablePassword
			}
			if err := d.send(ctx, []byte(pwd+"\n")); err != nil {
				return fmt.Errorf("enable password send: %w", err)
			}
			raw, err = d.Connection.ReadUntilFunc(ctx, d.defaultTimeout(), func(b []byte) bool {
				return matchesPrompt(d.Profile.PrivPrompt, b)
			})
			if err != nil {
				return fmt.Errorf("enable after password: %w", err)
			}
			normalized = utils.NormalizeLineEndings(utils.StripANSI(raw))
		}
	}
	d.prompt, _ = promptLine(normalized)
	return d.disablePaging(ctx)
}

// send requires mu to be held. Closing the session interrupts a blocked write.
func (d *Driver) send(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		d.retire()
		close(stopped)
	})
	err := d.Connection.Send(data)
	if !stop() {
		<-stopped
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// retire requires mu to be held.
func (d *Driver) retire() {
	if d.retired {
		return
	}
	d.retired = true
	d.prompt = nil
	_ = d.Connection.Stop()
}

// DisablePaging runs the paging-disable command if one is configured.
func (d *Driver) DisablePaging(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.disablePaging(ctx)
}

// disablePaging requires mu to be held.
func (d *Driver) disablePaging(ctx context.Context) error {
	if d.Profile.DisablePaging == "" {
		return nil
	}
	result, err := d.cmd(ctx, 0, d.Profile.DisablePaging)
	if err != nil {
		return fmt.Errorf("disable paging: %w", err)
	}
	if result.Failed {
		return fmt.Errorf("disable paging: %s", result.FailMsg)
	}
	return nil
}

// ─── Registry ────────────────────────────────────────────────────────────────

// Factory creates a device.Device from a Settings value.
type Factory func(device.Settings) device.Device

var registry = make(map[string]Factory)

// Register adds a named driver factory. Panics if the name is already registered
// (same contract as http.Handle — registration happens at init time).
func Register(name string, f Factory) {
	if _, exists := registry[name]; exists {
		panic(fmt.Sprintf("drivers: %q already registered", name))
	}
	registry[name] = f
}

// DriverExists reports whether a driver with the given name is registered.
func DriverExists(name string) bool {
	_, exists := registry[name]
	return exists
}

// NewDevice creates a device.Device using the named driver factory.
// Pass a non-nil enablePassword if the device requires a password after the
// enable command; pass nil if no enable password is needed.
func NewDevice(name string, connection device.Connection, timeout time.Duration, enablePassword *string) (device.Device, error) {
	f, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("drivers: %q not found", name)
	}
	return f(device.Settings{
		DriverName:     name,
		Connection:     connection,
		Timeout:        timeout,
		EnablePassword: enablePassword,
	}), nil
}
