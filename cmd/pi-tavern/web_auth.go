package main

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
)

const (
	envWebAuthToken   = "PI_TAVERN_WEB_TOKEN"
	minWebAuthToken   = 16
	generatedTokenLen = 32
)

// isLoopbackBindAddr parses a host:port listen address using net.SplitHostPort
// and net.ParseIP and reports whether it binds exclusively to loopback.
// Empty hosts (e.g. ":4329"), wildcard addresses ("0.0.0.0", "::"), LAN IPs,
// and non-localhost hostnames are treated as non-loopback.
func isLoopbackBindAddr(addr string) (bool, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false, fmt.Errorf("invalid --web address %q: %w", addr, err)
	}
	if strings.TrimSpace(port) == "" {
		return false, fmt.Errorf("invalid --web address %q: missing port", addr)
	}
	if host == "" {
		return false, nil
	}
	if strings.EqualFold(host, "localhost") {
		return true, nil
	}
	ipHost := host
	if idx := strings.IndexByte(ipHost, '%'); idx >= 0 {
		ipHost = ipHost[:idx]
	}
	ip := net.ParseIP(ipHost)
	if ip == nil {
		return false, nil
	}
	return ip.IsLoopback(), nil
}

func validateWebAuthToken(token string) error {
	if token == "" {
		return errors.New("web auth token must not be empty")
	}
	if len(token) < minWebAuthToken {
		return fmt.Errorf("web auth token is too weak: must be at least %d characters", minWebAuthToken)
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if c <= 0x20 || c == 0x7f {
			return errors.New("web auth token must not contain whitespace or control characters")
		}
	}
	return nil
}

func generateWebAuthToken() (string, error) {
	raw := make([]byte, generatedTokenLen)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate web auth token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// resolveWebAuthToken determines the operator authentication token for --web mode.
// On loopback addresses, auth is optional unless an explicit token is supplied.
// On non-loopback addresses, an explicit strong token is required or a 32-byte
// cryptographically random token is generated and printed once to stderr.
func resolveWebAuthToken(webAddr, tokenFile string, lookupEnv func(string) (string, bool), stderr io.Writer) (string, error) {
	loopback, err := isLoopbackBindAddr(webAddr)
	if err != nil {
		return "", err
	}

	tokenFile = strings.TrimSpace(tokenFile)
	if tokenFile != "" {
		raw, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", fmt.Errorf("read --web-token-file %q: %w", tokenFile, err)
		}
		tok := strings.TrimRight(string(raw), "\r\n")
		if err := validateWebAuthToken(tok); err != nil {
			return "", fmt.Errorf("invalid token in --web-token-file: %w", err)
		}
		return tok, nil
	}

	if lookupEnv != nil {
		if envTok, ok := lookupEnv(envWebAuthToken); ok {
			if err := validateWebAuthToken(envTok); err != nil {
				return "", fmt.Errorf("invalid %s: %w", envWebAuthToken, err)
			}
			return envTok, nil
		}
	}

	if loopback {
		return "", nil
	}

	tok, err := generateWebAuthToken()
	if err != nil {
		return "", err
	}
	if stderr != nil {
		_, _ = fmt.Fprintf(stderr, "Pi-Tavern non-loopback web auth token (shown once): %s\n", tok)
	}
	return tok, nil
}
