package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// fnOS masks the real WebUI password in the qBittorrent process arguments, the
// real value only lives in the memory of the download center process.
const maskedPassword = "********"

// passwordTTL bounds how long a scanned password is trusted before the process
// memory is scanned again.
const passwordTTL = 60 * time.Second

// The download center sends the plain-text password as the body of its login
// request, which makes it easy to spot in memory.
var webuiPasswordRe = regexp.MustCompile(`username=admin&password=([^\x00-\x20&]{1,64})`)

type Qbit struct {
	password   string
	passwords  []string
	uds        string
	refreshedAt time.Time
}

func NewQbit() *Qbit {
	return &Qbit{}
}

func (q *Qbit) GetPassword() (string, error) {
	// The download center rotates the password when it restarts, so the cached
	// value is only trusted for a short while.
	if q.password != "" && time.Since(q.refreshedAt) < passwordTTL {
		return q.password, nil
	}
	if err := q.refresh(); err != nil {
		return "", fmt.Errorf("refresh qbittorrent parameters: %w", err)
	}
	return q.password, nil
}

func (q *Qbit) GetUds() (string, error) {
	// uds should not be changed once set
	if q.uds != "" {
		return q.uds, nil
	}
	if err := q.refresh(); err != nil {
		return "", fmt.Errorf("refresh qbittorrent parameters: %w", err)
	}
	return q.uds, nil
}

// Reset drops the cached parameters so that the next call rescans the process
// state, this is needed after the download center rotates its password.
func (q *Qbit) Reset() {
	q.password = ""
	q.passwords = nil
	q.uds = ""
	q.refreshedAt = time.Time{}
}

// refresh checks if the qbittorrent-nox process is running and updates password and uds path
func (q *Qbit) refresh() error {
	fmt.Printf("refreshing qbittorrent-nox parameters\n")
	cmdline, err := findQbittorrentProcess()
	if err != nil {
		return fmt.Errorf("find process: %w", err)
	}

	uds, err := getCmdParams(cmdline, "webui-sock-path")
	if err != nil {
		return fmt.Errorf("get webui-sock-path: %w", err)
	}
	q.uds = uds

	candidates := passwordCandidates(cmdline)
	if len(candidates) == 0 {
		return fmt.Errorf("no webui password found: the process arguments are masked and the download center memory scan returned nothing")
	}

	q.passwords = candidates
	if len(candidates) == 1 {
		q.password = candidates[0]
		q.refreshedAt = time.Now()
		return nil
	}

	// Several values may be present in memory (old and current ones), keep the
	// first password the server actually accepts.
	q.password = pickWorkingPassword(uds, candidates)
	q.refreshedAt = time.Now()
	return nil
}

// passwordCandidates collects every plausible password, preferring the command
// line when fnOS did not mask it.
func passwordCandidates(cmdline string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(pw string) {
		if pw == "" || strings.Trim(pw, "*") == "" || seen[pw] {
			return
		}
		seen[pw] = true
		out = append(out, pw)
	}

	if pw, err := getCmdParams(cmdline, "webui-password"); err == nil {
		add(pw)
	}
	for _, pw := range passwordsFromDownloadCenter() {
		add(pw)
	}
	return out
}

// passwordsFromDownloadCenter scans the download center process memory for the
// plain-text WebUI password. It requires root (or CAP_SYS_PTRACE in a container
// sharing the host PID namespace).
func passwordsFromDownloadCenter() []string {
	pid, err := findDownloadCenterProcess()
	if err != nil {
		return nil
	}

	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return nil
	}
	f, err := os.Open(fmt.Sprintf("/proc/%d/mem", pid))
	if err != nil {
		return nil
	}
	defer f.Close()

	seen := make(map[string]bool)
	var out []string
	buf := make([]byte, 1<<20)

	for _, line := range strings.Split(string(maps), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.HasPrefix(fields[1], "r") {
			continue
		}
		bounds := strings.SplitN(fields[0], "-", 2)
		if len(bounds) != 2 {
			continue
		}
		start, err1 := strconv.ParseInt(bounds[0], 16, 64)
		end, err2 := strconv.ParseInt(bounds[1], 16, 64)
		if err1 != nil || err2 != nil || end <= start {
			continue
		}
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			continue
		}
		for pos := start; pos < end; {
			n, err := f.Read(buf)
			if n > 0 {
				for _, m := range webuiPasswordRe.FindAllSubmatch(buf[:n], -1) {
					pw := string(m[1])
					if seen[pw] {
						continue
					}
					seen[pw] = true
					out = append(out, pw)
				}
				pos += int64(n)
			}
			if err != nil {
				break
			}
		}
	}
	return out
}

func findDownloadCenterProcess() (int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		content, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			continue
		}
		cmdline := strings.ReplaceAll(string(content), "\x00", " ")
		if strings.Contains(cmdline, "dlcenter") {
			return pid, nil
		}
	}
	return 0, fmt.Errorf("download center process not found")
}

// pickWorkingPassword returns the first candidate accepted by qBittorrent.
func pickWorkingPassword(uds string, candidates []string) string {
	for _, pw := range candidates {
		if err := loginOnce(uds, pw); err == nil {
			return pw
		}
	}
	return candidates[0]
}

func loginOnce(uds string, password string) error {
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", uds)
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	body := "username=admin&password=" + url.QueryEscape(password)
	req, err := http.NewRequest(http.MethodPost, "http://unix/api/v2/auth/login", strings.NewReader(body))
	if err != nil {
		return err
	}
	// qBittorrent only accepts the bare "localhost" host when served over a
	// unix socket.
	req.Host = "localhost"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("login status %d", resp.StatusCode)
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
	if strings.TrimSpace(string(raw)) != "Ok." {
		return fmt.Errorf("login rejected")
	}
	return nil
}

func findQbittorrentProcess() (string, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return "", err
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}

		content, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			continue
		}
		// cmdline arguments are separated by null bytes
		cmdline := strings.ReplaceAll(string(content), "\x00", " ")
		if strings.Contains(cmdline, "trim-qbittorrent-nox") {
			return cmdline, nil
		}
	}
	return "", fmt.Errorf("qbittorrent-nox process not found")
}

func getCmdParams(cmd string, parameter string) (string, error) {
	// parse output(likes --webui-password=xxx) to get
	re := regexp.MustCompile(fmt.Sprintf(`--%s=(\S+)`, parameter))
	matches := re.FindStringSubmatch(cmd)
	if len(matches) > 1 {
		return matches[1], nil
	}

	return "", fmt.Errorf("no qbittorrent-nox process found")
}
