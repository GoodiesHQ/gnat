package device

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"golang.org/x/crypto/ssh"
)

func AllHostKeyAlgorithms() []string {
	return []string{
		"ssh-rsa",
		"ssh-dss",
		"ecdsa-sha2-nistp256",
		"sk-ecdsa-sha2-nistp256@openssh.com",
		"ecdsa-sha2-nistp384",
		"ecdsa-sha2-nistp521",
		"ssh-ed25519",
		"sk-ssh-ed25519@openssh.com",
		"rsa-sha2-256",
		"rsa-sha2-512",
		"ssh-rsa-cert-v01@openssh.com",
		"ssh-dss-cert-v01@openssh.com",
		"ecdsa-sha2-nistp256-cert-v01@openssh.com",
		"ecdsa-sha2-nistp384-cert-v01@openssh.com",
		"ecdsa-sha2-nistp521-cert-v01@openssh.com",
		"sk-ecdsa-sha2-nistp256-cert-v01@openssh.com",
		"ssh-ed25519-cert-v01@openssh.com",
		"sk-ssh-ed25519-cert-v01@openssh.com",
		"rsa-sha2-256-cert-v01@openssh.com",
		"rsa-sha2-512-cert-v01@openssh.com",
	}
}
func AllCiphers() []string {
	return []string{
		"aes128-ctr",
		"aes192-ctr",
		"aes256-ctr",
		"aes128-gcm@openssh.com",
		"aes256-gcm@openssh.com",
		"chacha20-poly1305@openssh.com",
		"arcfour256",
		"arcfour128",
		"arcfour",
		"aes128-cbc",
		"3des-cbc",
	}
}

func AllKeyExchanges() []string {
	return []string{
		"diffie-hellman-group1-sha1",
		"diffie-hellman-group14-sha1",
		"diffie-hellman-group14-sha256",
		"diffie-hellman-group16-sha512",
		"ecdh-sha2-nistp256",
		"ecdh-sha2-nistp384",
		"ecdh-sha2-nistp521",
		"curve25519-sha256@libssh.org",
		"curve25519-sha256",
		"diffie-hellman-group-exchange-sha1",
		"diffie-hellman-group-exchange-sha256",
	}
}

func UsernamePasswordConfig(username, password string) *ssh.ClientConfig {
	return &ssh.ClientConfig{
		User: username,
		Auth: []ssh.AuthMethod{
			ssh.Password(password),
		},
		HostKeyCallback:   ssh.InsecureIgnoreHostKey(),
		HostKeyAlgorithms: AllHostKeyAlgorithms(),
		Config: ssh.Config{
			Ciphers:      AllCiphers(),
			KeyExchanges: AllKeyExchanges(),
		},
		Timeout: 5 * time.Second,
	}
}

// SSHOptions configures an SSH device connection.
type SSHOptions struct {
	// MaxResponseBytes limits the raw bytes accepted per response.
	MaxResponseBytes   int           // Zero uses DefaultMaxResponseBytes.
	HostKey            ssh.PublicKey // HostKey pins the remote device's SSH host public key.
	HostKeyFingerprint string        // HostKeyFingerprint pins the remote device's OpenSSH SHA256: fingerprint.
}

func (o SSHOptions) hostKeyCallback(existing ssh.HostKeyCallback) (ssh.HostKeyCallback, error) {
	var pin ssh.HostKeyCallback
	switch {
	case o.HostKey != nil && o.HostKeyFingerprint != "":
		return nil, fmt.Errorf("set either HostKey or HostKeyFingerprint")
	case o.HostKey != nil:
		pin = ssh.FixedHostKey(o.HostKey)
	case o.HostKeyFingerprint != "":
		encoded, ok := strings.CutPrefix(o.HostKeyFingerprint, "SHA256:")
		digest, err := base64.RawStdEncoding.Strict().DecodeString(encoded)
		if !ok || err != nil || len(digest) != sha256.Size || base64.RawStdEncoding.EncodeToString(digest) != encoded {
			return nil, fmt.Errorf("invalid SSH host key fingerprint; expected OpenSSH SHA256 format")
		}
		pin = func(host string, _ net.Addr, key ssh.PublicKey) error {
			if got := ssh.FingerprintSHA256(key); got != o.HostKeyFingerprint {
				return fmt.Errorf("SSH host key fingerprint mismatch for %s: got %s, want %s", host, got, o.HostKeyFingerprint)
			}
			return nil
		}
	default:
		return existing, nil
	}
	if existing == nil {
		return pin, nil
	}
	return func(host string, remote net.Addr, key ssh.PublicKey) error {
		if err := pin(host, remote, key); err != nil {
			return err
		}
		return existing(host, remote, key)
	}, nil
}

// NewSSHConnection opens an SSH session with the default response limit.
func NewSSHConnection(ctx context.Context, host string, port uint16, config *ssh.ClientConfig) (Connection, func(), error) {
	return NewSSHConnectionWithOptions(ctx, host, port, config, SSHOptions{})
}

// NewSSHConnectionWithOptions uses config.Timeout for SSH setup, or DefaultTimeout if zero.
// The caller's context also controls the lifetime of the established session.
func NewSSHConnectionWithOptions(ctx context.Context, host string, port uint16, config *ssh.ClientConfig, options SSHOptions) (_ Connection, _ func(), setupErr error) {
	if options.MaxResponseBytes < 0 {
		return nil, nil, fmt.Errorf("maximum response size must be non-negative")
	}

	clientConfig := *config
	callback, err := options.hostKeyCallback(clientConfig.HostKeyCallback)
	if err != nil {
		return nil, nil, err
	}
	clientConfig.HostKeyCallback = callback

	// target formed from proper host + port joining
	target := net.JoinHostPort(host, strconv.Itoa(int(port)))

	timeout := config.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	setupCtx, cancelSetup := context.WithTimeout(ctx, timeout)
	defer cancelSetup()

	var dialer net.Dialer
	transport, err := dialer.DialContext(setupCtx, "tcp", target)
	if err != nil {
		return nil, nil, fmt.Errorf("dial %s: %w", target, err)
	}

	connection := &conn{transport: transport, maxResponseBytes: options.MaxResponseBytes}

	// enforce cleanup exactly once
	doneCh := make(chan struct{})
	var once sync.Once

	done := func() {
		once.Do(func() {
			_ = connection.Stop()
			close(doneCh)
		})
	}

	stopSetup := context.AfterFunc(setupCtx, done)
	defer func() {
		stopSetup()
		if setupErr != nil {
			done()
			if err := setupCtx.Err(); err != nil {
				setupErr = fmt.Errorf("ssh setup for %s: %w", target, err)
			}
		}
	}()

	go func() {
		select {
		case <-ctx.Done():
			done()
		case <-doneCh:
		}
	}()

	sshConn, channels, requests, err := ssh.NewClientConn(transport, target, &clientConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("ssh handshake: %w", err)
	}

	// build ssh client from parts
	client := ssh.NewClient(sshConn, channels, requests)
	go func() {
		_ = client.Wait()
		done()
	}()

	closeWhenDone := func(c io.Closer) {
		go func() {
			<-doneCh
			c.Close()
		}()
	}
	closeWhenDone(client)

	session, err := client.NewSession()
	if err != nil {
		return nil, nil, fmt.Errorf("new session: %w", err)
	}
	closeWhenDone(session)

	modes := ssh.TerminalModes{
		ssh.ECHO:          0,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	if err := session.RequestPty("xterm", 100, 250, modes); err != nil {
		return nil, nil, fmt.Errorf("request pty: %w", err)
	}

	pipeStdin, err := session.StdinPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("stdin pipe: %w", err)
	}

	pipeStdout, err := session.StdoutPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("stdout pipe: %w", err)
	}

	if err := session.Shell(); err != nil {
		return nil, nil, fmt.Errorf("start shell: %w", err)
	}

	connection.mu.Lock()
	connection.stdin = pipeStdin
	connection.stdout = pipeStdout
	connection.mu.Unlock()

	connection.mu.RLock()
	err = connection.err
	connection.mu.RUnlock()

	// Disarm setup cancellation before returning the live session.
	stopSetup()
	if err := setupCtx.Err(); err != nil {
		return nil, nil, err
	}

	if err != nil {
		return nil, nil, fmt.Errorf("ssh connection failed during setup: %w", err)
	}

	log.Debug().Msgf("ssh session established to %s", target)
	return connection, done, nil
}
