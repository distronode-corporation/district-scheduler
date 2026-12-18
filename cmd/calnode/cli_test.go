package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/calnode/calnode/internal/db"
	"github.com/calnode/calnode/internal/keyvault"
)

// The commands in this package end in os.Exit, so they are tested the way an operator
// runs them: as a separate process. The test binary re-executes itself with
// cliChildArgs set, and TestMain then runs main() with those arguments instead of the
// tests. A run under -cover also hands the child the parent's coverage directory, where
// the child's counters are written on exit and merged into the parent's profile.
const cliChildArgs = "CALNODE_CLI_TEST_ARGS"

func TestMain(m *testing.M) {
	if raw, ok := os.LookupEnv(cliChildArgs); ok {
		var args []string
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			fmt.Fprintf(os.Stderr, "cli child: bad %s: %v\n", cliChildArgs, err)
			os.Exit(2)
		}
		os.Args = append([]string{"calnode"}, args...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// cliRun is one finished invocation of the binary.
type cliRun struct {
	code           int
	stdout, stderr string
}

// cliCommand builds the child process. env is the whole environment apart from PATH,
// HOME and the coverage directory, so a developer's own DATABASE_URL or
// CALNODE_ENCRYPTION_KEY cannot leak into what is being tested. The working directory
// is a fresh one, so godotenv finds no .env either.
func cliCommand(t *testing.T, env []string, args ...string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self) // #nosec G204 -- the test binary re-executing itself
	cmd.Dir = t.TempDir()
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + cmd.Dir,
		cliChildArgs + "=" + string(encoded),
	}, env...)
	if f := flag.Lookup("test.gocoverdir"); f != nil && f.Value.String() != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+f.Value.String())
	}
	return cmd
}

func runCLI(t *testing.T, env []string, args ...string) cliRun {
	t.Helper()
	cmd := cliCommand(t, env, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	var exitErr *exec.ExitError
	switch {
	case errors.As(err, &exitErr):
		code = exitErr.ExitCode()
	case err != nil:
		t.Fatalf("running %v: %v", args, err)
	}
	return cliRun{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func (r cliRun) mustFail(t *testing.T, what, wantStderr string) {
	t.Helper()
	if r.code != 1 {
		t.Fatalf("%s: exit code %d, want 1\nstdout: %s\nstderr: %s", what, r.code, r.stdout, r.stderr)
	}
	if !strings.Contains(r.stderr, wantStderr) {
		t.Errorf("%s: stderr does not say %q:\n%s", what, wantStderr, r.stderr)
	}
}

func (r cliRun) mustSucceed(t *testing.T, what, wantStdout string) {
	t.Helper()
	if r.code != 0 {
		t.Fatalf("%s: exit code %d, want 0\nstdout: %s\nstderr: %s", what, r.code, r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout, wantStdout) {
		t.Errorf("%s: stdout does not say %q:\n%s", what, wantStdout, r.stdout)
	}
}

// sqliteFile creates a migrated single-tenant SQLite database on disk, which is what
// the commands open, and returns its URL and a handle for the test's own reads.
func sqliteFile(t *testing.T) (string, *db.DB) {
	t.Helper()
	url := "sqlite://" + filepath.Join(t.TempDir(), "calnode.db")
	database, err := db.OpenDB(url)
	if err != nil {
		t.Fatalf("open %s: %v", url, err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return url, database
}

func TestResetAdmin_resetsThePasswordAndTurnsOnEmailLogin(t *testing.T) {
	url, database := sqliteFile(t)
	if _, err := database.Exec(
		`INSERT INTO users (id, email, name, password_hash, email_login) VALUES ('u1', 'owner@example.com', 'Owner', 'old', 0)`); err != nil {
		t.Fatal(err)
	}

	runCLI(t, []string{"DATABASE_URL=" + url}, "reset-admin", "owner@example.com", "a-new-long-password").
		mustSucceed(t, "reset-admin", "password reset for owner@example.com")

	var hash string
	var emailLogin int
	if err := database.QueryRow(`SELECT password_hash, email_login FROM users WHERE id = 'u1'`).Scan(&hash, &emailLogin); err != nil {
		t.Fatal(err)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte("a-new-long-password")); err != nil {
		t.Errorf("the stored hash does not match the new password: %v", err)
	}
	if emailLogin != 1 {
		t.Errorf("email_login = %d after reset-admin; the reset is useless unless it is on", emailLogin)
	}
}

func TestResetAdmin_refusals(t *testing.T) {
	url, _ := sqliteFile(t)

	runCLI(t, []string{"DATABASE_URL=" + url}, "reset-admin", "nobody@example.com", "a-new-long-password").
		mustFail(t, "unknown address", `no user found with email "nobody@example.com"`)

	runCLI(t, []string{"DATABASE_URL=" + url}, "reset-admin", "only-one-argument").
		mustFail(t, "missing password", "error:")

	// A database that cannot be opened is reported, not a panic.
	runCLI(t, []string{"DATABASE_URL=mysql://nope"}, "reset-admin", "owner@example.com", "a-new-long-password").
		mustFail(t, "unopenable database", "failed to open database")

	// Multi-tenant without --workspace is refused before anything is opened (the
	// reason is in TestParseResetAdmin_requiresWorkspaceUnderMultiTenant).
	runCLI(t, []string{"MULTI_TENANT=true", "DATABASE_URL=" + url}, "reset-admin", "owner@example.com", "a-new-long-password").
		mustFail(t, "multi-tenant without a workspace", "--workspace")

	// With a workspace, the pair still has to open: SQLite has no second role.
	runCLI(t, []string{"MULTI_TENANT=true", "DATABASE_URL=" + url, "DATABASE_ADMIN_URL=" + url},
		"reset-admin", "--workspace=acme", "owner@example.com", "a-new-long-password").
		mustFail(t, "multi-tenant on SQLite", "failed to open database pair")
}

// initVault creates the keystore the way the first server start does.
func initVault(t *testing.T, database *db.DB, platformSecret, recoverySecret string) [32]byte {
	t.Helper()
	v, err := keyvault.Open(database, platformSecret, recoverySecret, false)
	if err != nil {
		t.Fatalf("keyvault.Open: %v", err)
	}
	return v.DEK()
}

func TestRotateKey_rewrapsTheSameDEKUnderTheNewSecret(t *testing.T) {
	url, database := sqliteFile(t)
	dek := initVault(t, database, "old-platform-secret-0123456789", "recovery-secret-0123456789")

	runCLI(t, []string{"DATABASE_URL=" + url, "CALNODE_ENCRYPTION_KEY=old-platform-secret-0123456789"},
		"rotate-key", "new-platform-secret-0123456789").
		mustSucceed(t, "rotate-key", "key rotated")

	v, err := keyvault.Open(database, "new-platform-secret-0123456789", "recovery-secret-0123456789", false)
	if err != nil {
		t.Fatalf("the new secret does not open the vault after rotate-key: %v", err)
	}
	if v.DEK() != dek {
		t.Error("rotate-key changed the DEK; every encrypted column would now be unreadable")
	}
	if _, err := keyvault.Open(database, "old-platform-secret-0123456789", "recovery-secret-0123456789", false); err == nil {
		t.Error("the old secret still opens the vault after rotate-key")
	}
}

func TestRotateKey_refusals(t *testing.T) {
	url, database := sqliteFile(t)
	initVault(t, database, "old-platform-secret-0123456789", "recovery-secret-0123456789")
	dbEnv := "DATABASE_URL=" + url

	runCLI(t, []string{dbEnv}, "rotate-key").mustFail(t, "no argument", "usage: calnode rotate-key")
	runCLI(t, []string{dbEnv}, "rotate-key", "").mustFail(t, "empty argument", "usage: calnode rotate-key")
	runCLI(t, []string{dbEnv}, "rotate-key", "new-platform-secret-0123456789").
		mustFail(t, "no current secret", "CALNODE_ENCRYPTION_KEY is not set")
	runCLI(t, []string{dbEnv, "CALNODE_ENCRYPTION_KEY=old-platform-secret-0123456789"},
		"rotate-key", "old-platform-secret-0123456789").
		mustFail(t, "same secret", "identical to the current one")
	runCLI(t, []string{dbEnv, "CALNODE_ENCRYPTION_KEY=not-the-platform-secret-at-all"},
		"rotate-key", "new-platform-secret-0123456789").
		mustFail(t, "wrong current secret", "error:")
	runCLI(t, []string{"DATABASE_URL=mysql://nope", "CALNODE_ENCRYPTION_KEY=old-platform-secret-0123456789"},
		"rotate-key", "new-platform-secret-0123456789").
		mustFail(t, "unopenable database", "open database")

	// None of the refusals touched the keystore: the original secret still opens it.
	if _, err := keyvault.Open(database, "old-platform-secret-0123456789", "recovery-secret-0123456789", false); err != nil {
		t.Errorf("a refused rotate-key changed the keystore: %v", err)
	}
}

func TestRecoverKey_restoresAccessWithTheRecoverySecret(t *testing.T) {
	url, database := sqliteFile(t)
	dek := initVault(t, database, "lost-platform-secret-0123456789", "recovery-secret-0123456789")

	runCLI(t, []string{"DATABASE_URL=" + url, "CALNODE_RECOVERY_SECRET=recovery-secret-0123456789"},
		"recover-key", "replacement-secret-0123456789").
		mustSucceed(t, "recover-key", "recovery complete")

	v, err := keyvault.Open(database, "replacement-secret-0123456789", "recovery-secret-0123456789", false)
	if err != nil {
		t.Fatalf("the replacement secret does not open the vault after recover-key: %v", err)
	}
	if v.DEK() != dek {
		t.Error("recover-key produced a different DEK; the existing data would be unreadable")
	}
}

func TestRecoverKey_refusals(t *testing.T) {
	url, database := sqliteFile(t)
	initVault(t, database, "lost-platform-secret-0123456789", "recovery-secret-0123456789")
	dbEnv := "DATABASE_URL=" + url

	runCLI(t, []string{dbEnv}, "recover-key").mustFail(t, "no argument", "usage: calnode recover-key")
	runCLI(t, []string{dbEnv}, "recover-key", "replacement-secret-0123456789").
		mustFail(t, "no recovery secret", "CALNODE_RECOVERY_SECRET is not set")
	runCLI(t, []string{dbEnv, "CALNODE_RECOVERY_SECRET=not-the-recovery-secret-at-all"},
		"recover-key", "replacement-secret-0123456789").
		mustFail(t, "wrong recovery secret", "error:")
	runCLI(t, []string{"DATABASE_URL=mysql://nope", "CALNODE_RECOVERY_SECRET=recovery-secret-0123456789"},
		"recover-key", "replacement-secret-0123456789").
		mustFail(t, "unopenable database", "open database")

	if _, err := keyvault.Open(database, "lost-platform-secret-0123456789", "recovery-secret-0123456789", false); err != nil {
		t.Errorf("a refused recover-key changed the keystore: %v", err)
	}
}

// TestMCPStdio_speaksTheProtocolOnStdout drives a real MCP handshake over the pipes an
// agent would use. stdout must carry only JSON-RPC: a log line there would corrupt the
// stream, which is why the command logs to stderr.
func TestMCPStdio_speaksTheProtocolOnStdout(t *testing.T) {
	url, _ := sqliteFile(t)
	cmd := cliCommand(t, []string{"DATABASE_URL=" + url}, "mcp")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(stdoutPipe)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	next := func(what string) map[string]any {
		t.Helper()
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("%s: stdout closed\nstderr: %s", what, stderr.String())
			}
			var msg map[string]any
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				t.Fatalf("%s: stdout carried a line that is not JSON-RPC: %q", what, line)
			}
			return msg
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: no response within 30s\nstderr: %s", what, stderr.String())
		}
		return nil
	}

	send := func(s string) {
		t.Helper()
		if _, err := io.WriteString(stdin, s+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"cli-test","version":"1"}}}`)
	init := next("initialize")
	result, _ := init["result"].(map[string]any)
	if _, ok := result["serverInfo"]; !ok {
		t.Fatalf("initialize: no serverInfo in %v", init)
	}
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	list := next("tools/list")
	result, _ = list["result"].(map[string]any)
	tools, _ := result["tools"].([]any)
	if len(tools) == 0 {
		t.Fatalf("tools/list: no tools in %v", list)
	}

	// Closing stdin is how an agent ends the session (the MCP stdio transport's
	// shutdown), and the process must then exit by itself. It used to hang here:
	// draining the background worker waited on a context nothing had cancelled.
	_ = stdin.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("calnode mcp exit after stdin closed: %v\nstderr: %s", err, stderr.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("calnode mcp did not exit within 30s of stdin closing")
	}
	if !strings.Contains(stderr.String(), "MCP server ready") {
		t.Errorf("the ready line is not on stderr:\n%s", stderr.String())
	}
}

func TestMCPStdio_refusals(t *testing.T) {
	runCLI(t, []string{"MULTI_TENANT=true"}, "mcp").mustFail(t, "multi-tenant", "error:")
	runCLI(t, []string{"DATABASE_URL=mysql://nope"}, "mcp").mustFail(t, "unopenable database", "failed to open database")
	// An https BASE_URL is production: the vault refuses to invent a key.
	url, _ := sqliteFile(t)
	runCLI(t, []string{"DATABASE_URL=" + url, "BASE_URL=https://cal.example.com"}, "mcp").
		mustFail(t, "no encryption key in production", "keyvault failed to open")
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
}

// TestServe_startsServesAndShutsDownOnSIGTERM boots the server the way a container
// does, waits for it to answer, and stops it with the signal an orchestrator sends.
func TestServe_startsServesAndShutsDownOnSIGTERM(t *testing.T) {
	url, _ := sqliteFile(t)
	port := freePort(t)
	cmd := cliCommand(t, []string{
		"DATABASE_URL=" + url,
		"PORT=" + port,
		"BASE_URL=http://127.0.0.1:" + port,
		"GOOGLE_CLIENT_ID=a-client-id-that-is-longer-than-twenty",
	})
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(60 * time.Second)
	for {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://127.0.0.1:"+port+"/healthz", nil)
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case err := <-done:
			t.Fatalf("the server exited before answering: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no 200 from /healthz within 60s\nstdout: %s", stdout.String())
		}
		time.Sleep(100 * time.Millisecond)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exit after SIGTERM: %v\nstdout: %s", err, stdout.String())
		}
	case <-time.After(90 * time.Second):
		t.Fatal("the server did not stop within 90s of SIGTERM")
	}
	for _, want := range []string{"database migrations applied", "server listening", "shutting down", "server stopped"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("the log does not say %q:\n%s", want, stdout.String())
		}
	}
	// The client id is logged only as a prefix.
	if strings.Contains(stdout.String(), "a-client-id-that-is-longer-than-twenty") {
		t.Error("the whole Google client id was logged; only its prefix should be")
	}
}

func TestServe_refusesToStart(t *testing.T) {
	url, _ := sqliteFile(t)
	for _, tc := range []struct {
		name, want string
		env        []string
	}{
		{"an unreadable setting", "invalid configuration", []string{"DATABASE_URL=" + url, "ADMIN_SPA=maybe"}},
		{"an unopenable database", "failed to open database", []string{"DATABASE_URL=mysql://nope"}},
		{"multi-tenant on SQLite", "invalid configuration", []string{"DATABASE_URL=" + url, "MULTI_TENANT=true"}},
		{"production without an encryption key", "keyvault: failed to open", []string{"DATABASE_URL=" + url, "BASE_URL=https://cal.example.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCLI(t, tc.env)
			if r.code != 1 {
				t.Fatalf("exit code %d, want 1\nstdout: %s\nstderr: %s", r.code, r.stdout, r.stderr)
			}
			// The server logs JSON to stdout; the reason has to be in it.
			if !strings.Contains(r.stdout, tc.want) {
				t.Errorf("the log does not say %q:\n%s", tc.want, r.stdout)
			}
		})
	}
}
