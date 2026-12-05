// Command drive is a CROSS-PLATFORM end-to-end check of the three ghactrl binaries, written in Go so it
// runs natively on Linux, macOS and Windows runners (no bash, no make). It uses the built binaries in
// $GHACTRL_BIN and asserts the whole loop:
//
//	server up -> register -> mint secret (jobname unique) -> agent connects + adopts identity -> operator
//	runs a command -> a local HTTP service is published under the jobname -> setproxy clear (502) ->
//	setproxy set (200).
//
// It DOES NOT test GitHub dispatch (that needs a real workflow); it tests everything the agent does once
// it is launched, on whatever platform this runs.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "E2E FAILED:", err)
		os.Exit(1)
	}
	fmt.Println("ALL E2E CHECKS PASSED on", runtime.GOOS+"/"+runtime.GOARCH)
}

func run() error {
	bin := os.Getenv("GHACTRL_BIN")
	if bin == "" {
		return fmt.Errorf("set GHACTRL_BIN to the directory with the built binaries")
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	// Prefer the unsuffixed name (what the workflow's `go build -o bin/ghactrl-X` produces); fall back
	// to make's suffixed dist/ghactrl-X-<goos>-<goarch>.
	pick := func(name string) string {
		for _, cand := range []string{
			filepath.Join(bin, name+ext),
			filepath.Join(bin, name+"-"+runtime.GOOS+"-"+runtime.GOARCH+ext),
		} {
			if _, err := os.Stat(cand); err == nil {
				return cand
			}
		}
		return filepath.Join(bin, name+ext)
	}
	srvBin := pick("ghactrl-server")
	agentBin := pick("ghactrl-agent")
	cliBin := pick("ghactrl-cli")

	port := freePort()
	svcPort := freePort()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	addr := fmt.Sprintf("ws://127.0.0.1:%d/ws", port)
	opKey := "opkey-e2e"

	// ---- local service the agent will publish ----
	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, "hello from the local service\n")
		})
		http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", svcPort), mux)
	}()
	waitTCP(svcPort)

	// ---- server ----
	srv := exec.Command(srvBin, "-http", fmt.Sprintf("127.0.0.1:%d", port))
	srv.Env = append(os.Environ(), "GHACTRL_OPERATOR_KEY="+opKey, "GHACTRL_ADDR="+addr)
	srv.Stdout, srv.Stderr = os.Stderr, os.Stderr
	if err := srv.Start(); err != nil {
		return err
	}
	defer srv.Process.Kill()
	if err := waitHTTP(base+"/healthz", 30*time.Second); err != nil {
		return fmt.Errorf("server: %w", err)
	}

	// ---- register + secret ----
	if err := runCLI(cliBin, opKey, "register", "--server", base, "--name", "agent-A", "--email", "agent-A@users.noreply.github.com"); err != nil {
		return fmt.Errorf("register: %w", err)
	}
	job := fmt.Sprintf("e2e-%d", time.Now().UnixNano())
	secret, code := mintSecret(base, opKey, job, "agent-A")
	if code != 200 || secret == "" {
		return fmt.Errorf("mint secret: http %d", code)
	}
	if _, code2 := mintSecret(base, opKey, job, "agent-A"); code2 != 409 {
		return fmt.Errorf("jobname reuse: http %d, want 409", code2)
	}
	fmt.Println("  jobname uniqueness OK (409)")

	// ---- agent ----
	agent := exec.Command(agentBin, "-server", addr, "-job", job, "-secret", secret,
		"-proxy", fmt.Sprintf("http://127.0.0.1:%d", svcPort))
	agent.Env = os.Environ()
	var agentLog bytes.Buffer
	agent.Stdout, agent.Stderr = &agentLog, &agentLog
	if err := agent.Start(); err != nil {
		return err
	}
	defer agent.Process.Kill()
	// wait for the identity line
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(agentLog.String(), "identity: agent-A") {
		time.Sleep(200 * time.Millisecond)
	}
	if !strings.Contains(agentLog.String(), "identity: agent-A") {
		return fmt.Errorf("agent did not adopt identity; log:\n%s", agentLog.String())
	}
	fmt.Println("  agent adopted identity OK")

	// ---- operator runs a command ----
	out, err := cliOut(cliBin, opKey, "operator", "--server", base, "--job", job, "--exec", "echo E2E_OK")
	if err != nil || !strings.Contains(out, "E2E_OK") {
		return fmt.Errorf("operator exec: %v; out=%q", err, out)
	}
	fmt.Println("  operator control OK")

	// ---- a SCRIPT job (agentkit) and env, over the same control channel ----
	cmd := exec.Command(cliBin, "run", "--server", base, "--job", job,
		"--lang", "bash", "--line", `echo "script says $WHO"`, "--env", "WHO=e2e", "--wait")
	cmd.Env = append(os.Environ(), "GHACTRL_OPERATOR_KEY="+opKey)
	var sb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &sb, &sb
	if err := cmd.Run(); err != nil || !strings.Contains(sb.String(), "script says e2e") {
		return fmt.Errorf("script job: %v; out=%q", err, sb.String())
	}
	fmt.Println("  script job + env OK")

	// ---- proxy ----
	body, err := httpGet(base + "/?jobname=" + job)
	if err != nil || !strings.Contains(body, "hello from the local service") {
		return fmt.Errorf("proxy: %v; body=%q", err, body)
	}
	fmt.Println("  proxy forwarding OK")

	// ---- setproxy clear -> 502 ----
	if _, err := cliOut(cliBin, opKey, "operator", "--server", base, "--job", job, "--setproxy", ""); err != nil {
		return fmt.Errorf("setproxy clear: %w", err)
	}
	if code, _ := httpCode(base + "/?jobname=" + job); code != 502 {
		return fmt.Errorf("after clear: %d, want 502", code)
	}
	fmt.Println("  proxy clear OK (502)")

	// ---- setproxy set -> 200 ----
	if _, err := cliOut(cliBin, opKey, "operator", "--server", base, "--job", job, "--setproxy",
		fmt.Sprintf("http://127.0.0.1:%d", svcPort)); err != nil {
		return fmt.Errorf("setproxy set: %w", err)
	}
	if code, _ := httpCode(base + "/?jobname=" + job); code != 200 {
		return fmt.Errorf("after re-set: %d, want 200", code)
	}
	fmt.Println("  runtime proxy switch OK (200)")
	return nil
}

// ---- helpers ----------------------------------------------------------------------------

func runCLI(bin, key string, args ...string) error {
	_, err := cliOut(bin, key, args...)
	return err
}

func cliOut(bin, key string, args ...string) (string, error) {
	c := exec.Command(bin, args...)
	c.Env = append(os.Environ(), "GHACTRL_OPERATOR_KEY="+key)
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	err := c.Run()
	return out.String(), err
}

func mintSecret(base, key, job, user string) (string, int) {
	b, _ := json.Marshal(map[string]string{"jobname": job, "user": user})
	req, _ := http.NewRequest("POST", base+"/secret", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", 0
	}
	defer resp.Body.Close()
	var out struct {
		Secret string `json:"secret"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	return out.Secret, resp.StatusCode
}

func httpGet(url string) (string, error) {
	resp, err := http.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), nil
}

func httpCode(url string) (int, error) {
	resp, err := http.Get(url)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func waitTCP(port int) {
	for i := 0; i < 100; i++ {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
		if err == nil {
			c.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func waitHTTP(url string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return nil
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("not ready: %s", url)
}
