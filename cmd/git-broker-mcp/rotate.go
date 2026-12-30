package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/giovdk21/git-broker-mcp/internal/audit"
	"github.com/giovdk21/git-broker-mcp/internal/config"
)

const tokenSecretBytes = 16

// runRotateToken runs the rotate-token subcommand with injectable streams so
// confirmation and output can be tested without a terminal.
func runRotateToken(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("rotate-token", flag.ContinueOnError)
	flags.SetOutput(stderr)
	defaultPath, err := config.DefaultPath()
	if err != nil {
		defaultPath = "config.json"
	}
	configPath := flags.String("config-file", defaultPath, "path to the existing JSON config file")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: git-broker-mcp rotate-token [--config-file <path>] <token-id>")
		return 2
	}
	return rotateTokenSecret(*configPath, flags.Arg(0), stdin, stdout, stderr)
}

func rotateTokenSecret(configPath, tokenID string, stdin io.Reader, stdout, stderr io.Writer) int {
	cfg, err := config.Load(configPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(stderr, "git-broker-mcp: config file not found: %s (rotate-token requires an existing config)\n", configPath)
		} else {
			fmt.Fprintf(stderr, "git-broker-mcp: %v\n", err)
		}
		return 1
	}
	if _, ok := cfg.Tokens[tokenID]; !ok {
		fmt.Fprintf(stderr, "git-broker-mcp: token %q not found in %s\n", tokenID, configPath)
		return 1
	}

	fmt.Fprintf(stdout, "Rotate secret for token %q? [y/N]: ", tokenID)
	answer, readErr := bufio.NewReader(stdin).ReadString('\n')
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		fmt.Fprintf(stderr, "git-broker-mcp: read confirmation: %v\n", readErr)
		return 1
	}
	answer = strings.TrimSpace(answer)
	if !strings.EqualFold(answer, "y") && !strings.EqualFold(answer, "yes") {
		fmt.Fprintln(stdout, "Cancelled; no changes made.")
		return 0
	}

	newSecret, err := generateTokenSecret()
	if err != nil {
		fmt.Fprintf(stderr, "git-broker-mcp: %v\n", err)
		return 1
	}
	auditLog, err := audit.Open(cfg.Audit.Path, cfg.HostIdentity.String())
	if err != nil {
		fmt.Fprintf(stderr, "git-broker-mcp: %v\n", err)
		return 1
	}
	defer auditLog.Close()

	tok := cfg.Tokens[tokenID]
	tok.Secret = newSecret
	cfg.Tokens[tokenID] = tok
	if err := config.Save(configPath, cfg); err != nil {
		fmt.Fprintf(stderr, "git-broker-mcp: save rotated config: %v\n", err)
		return 1
	}
	auditLog.Log(audit.Event{
		Tool:   "config_token_rotate",
		Status: "ok",
		Params: map[string]any{"token_id": tokenID},
	})

	fmt.Fprintf(stdout, "Rotated secret for token %q.\nNew secret: %s\n", tokenID, newSecret)
	fmt.Fprintln(stdout, "Restart the broker for the new secret to take effect, and update any clients using this token.")
	return 0
}

// generateTokenSecret matches the config editor's new-token format: 16 random
// bytes encoded as 32 lowercase hexadecimal characters.
func generateTokenSecret() (string, error) {
	var secret [tokenSecretBytes]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", fmt.Errorf("generate token secret: %w", err)
	}
	return hex.EncodeToString(secret[:]), nil
}
