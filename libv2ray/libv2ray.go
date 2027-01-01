package libv2ray

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"filippo.io/age"
	"filippo.io/age/armor"
	mobasset "golang.org/x/mobile/asset"
	// Preserve gomobile in module graph
	_ "golang.org/x/mobile/bind"

	corestats "github.com/xtls/xray-core/app/stats"
	xnet "github.com/xtls/xray-core/common/net"
	corefilesystem "github.com/xtls/xray-core/common/platform/filesystem"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"

	// Register all protocols and features for Xray-core
	_ "github.com/xtls/xray-core/main/distro/all"
)

var (
	envMu          sync.Mutex
	tunLifecycleMu sync.Mutex
	activeTunFd    int
)

func setTunFdEnvLocked(fd int) {
	envMu.Lock()
	defer envMu.Unlock()
	activeTunFd = fd
	if fd > 0 {
		fdStr := strconv.Itoa(fd)
		_ = os.Setenv("xray.tun.fd", fdStr)
		_ = os.Setenv("XRAY_TUN_FD", fdStr)
	} else {
		_ = os.Unsetenv("xray.tun.fd")
		_ = os.Unsetenv("XRAY_TUN_FD")
	}
}

func unsetTunFdEnvIfOwnedLocked(fd int) {
	envMu.Lock()
	defer envMu.Unlock()
	if fd > 0 && activeTunFd != fd {
		return
	}
	activeTunFd = 0
	_ = os.Unsetenv("xray.tun.fd")
	_ = os.Unsetenv("XRAY_TUN_FD")
}

// CheckVersionX returns the exact bundled Xray-core version string.
func CheckVersionX() string {
	return core.Version()
}

// FreeOSMemory triggers an asynchronous Go GC and returns unused heap pages to Android OS.
func FreeOSMemory() {
	go func() {
		runtime.GC()
		debug.FreeOSMemory()
	}()
}

// InitCoreEnv initializes asset paths and runtime environment for Android
func InitCoreEnv(envPath string, key string) {
	envMu.Lock()
	defer envMu.Unlock()

	if envPath != "" {
		_ = os.Setenv("xray.location.asset", envPath)
		_ = os.Setenv("v2ray.location.asset", envPath)
	}
	if key != "" {
		_ = os.Setenv("xray.xudp.basekey", key)
	}
	cleanEnvPath := ""
	if envPath != "" {
		cleanEnvPath = filepath.Clean(envPath)
	}
	corefilesystem.NewFileReader = func(path string) (io.ReadCloser, error) {
		if cleanEnvPath != "" {
			prefix := cleanEnvPath + string(os.PathSeparator)
			var candidate string
			if filepath.IsAbs(path) {
				candidate = filepath.Clean(path)
			} else {
				candidate = filepath.Clean(filepath.Join(cleanEnvPath, path))
			}
			// Strictly confine file reads inside envPath to prevent ext:../../ path traversal
			if strings.HasPrefix(candidate, prefix) {
				if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
					return os.Open(candidate)
				}
			}
		}
		file := filepath.Base(path)
		if file == "" || file == "." || file == ".." || strings.ContainsAny(file, `/\`) {
			return nil, fmt.Errorf("invalid asset path")
		}
		return mobasset.Open(file)
	}
}

// CoreCallbackHandler handles lifecycle events emitted by Xray core
type CoreCallbackHandler interface {
	OnEmitStatus(status int64, message string) int64
	Shutdown() int64
	Startup() int64
}

// CoreController manages the active Xray-core instance
type CoreController struct {
	mu        sync.RWMutex
	instance  *core.Instance
	callback  CoreCallbackHandler
	isRunning bool
	activeFd  int
}

// NewCoreController creates a new CoreController instance
func NewCoreController(s CoreCallbackHandler) *CoreController {
	return &CoreController{
		callback: s,
	}
}

// StartLoop initializes and starts the Xray core loop with the provided JSON config
func (c *CoreController) StartLoop(configContent string, fd int) error {
	tunLifecycleMu.Lock()
	c.mu.Lock()
	if c.isRunning {
		c.mu.Unlock()
		tunLifecycleMu.Unlock()
		return errors.New("core is already running")
	}

	setTunFdEnvLocked(fd)

	rawConfig, err := serial.DecodeJSONConfig(strings.NewReader(configContent))
	if err != nil {
		unsetTunFdEnvIfOwnedLocked(fd)
		c.mu.Unlock()
		tunLifecycleMu.Unlock()
		return fmt.Errorf("failed to decode config: %w", err)
	}

	coreConfig, err := rawConfig.Build()
	if err != nil {
		unsetTunFdEnvIfOwnedLocked(fd)
		c.mu.Unlock()
		tunLifecycleMu.Unlock()
		return fmt.Errorf("failed to build core config: %w", err)
	}

	server, err := core.New(coreConfig)
	if err != nil {
		unsetTunFdEnvIfOwnedLocked(fd)
		c.mu.Unlock()
		tunLifecycleMu.Unlock()
		return fmt.Errorf("failed to create core instance: %w", err)
	}

	if err := server.Start(); err != nil {
		_ = server.Close()
		unsetTunFdEnvIfOwnedLocked(fd)
		c.mu.Unlock()
		tunLifecycleMu.Unlock()
		return fmt.Errorf("failed to start core instance: %w", err)
	}

	c.instance = server
	c.isRunning = true
	c.activeFd = fd
	cb := c.callback
	c.mu.Unlock()
	tunLifecycleMu.Unlock()

	// Invoke foreign JNI callback strictly outside locks to avoid re-entrant deadlock
	if cb != nil {
		cb.Startup()
	}

	return nil
}

// StopLoop gracefully terminates the Xray core instance
func (c *CoreController) StopLoop() error {
	tunLifecycleMu.Lock()
	c.mu.Lock()
	if !c.isRunning || c.instance == nil {
		c.mu.Unlock()
		tunLifecycleMu.Unlock()
		return nil
	}

	err := c.instance.Close()
	c.instance = nil
	c.isRunning = false
	ownedFd := c.activeFd
	c.activeFd = 0
	unsetTunFdEnvIfOwnedLocked(ownedFd)
	cb := c.callback
	c.mu.Unlock()
	tunLifecycleMu.Unlock()

	if cb != nil {
		cb.Shutdown()
	}

	// Reclaim Xray geoip/geosite heap asynchronously so StopLoop never stalls reconnects
	go func() {
		runtime.GC()
		debug.FreeOSMemory()
	}()

	return err
}

// IsRunning returns whether the core loop is currently active
func (c *CoreController) IsRunning() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.isRunning
}

// QueryAllOutboundTrafficStats queries traffic statistics from Xray stats manager.
// Returns tab/newline-delimited records: "tag\tdirection\tvalue\n" so tags containing
// commas or semicolons never corrupt parsing.
func (c *CoreController) QueryAllOutboundTrafficStats() string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if !c.isRunning || c.instance == nil {
		return ""
	}

	manager := c.instance.Stats
	if manager == nil {
		return ""
	}

	var sb strings.Builder
	// Visit all outbound traffic counters (format: outbound>>><tag>>>>traffic>>><downlink|uplink>)
	manager.VisitCounters(func(name string, counter corestats.Counter) bool {
		if !strings.HasPrefix(name, "outbound>>>") {
			return true
		}
		parts := strings.Split(name, ">>>")
		if len(parts) == 4 && parts[2] == "traffic" && parts[1] != "fragment-out" {
			val := counter.Set(0)
			if val > 0 {
				cleanTag := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(parts[1])
				sb.WriteString(fmt.Sprintf("%s\t%s\t%d\n", cleanTag, parts[3], val))
			}
		}
		return true
	})

	return sb.String()
}

// MeasureOutboundDelay tests latency strictly through the configured Xray outbound in milliseconds.
func MeasureOutboundDelay(configContent string, testURL string) (int64, error) {
	if testURL == "" {
		testURL = "https://cp.cloudflare.com/generate_204"
	}

	rawConfig, err := serial.DecodeJSONConfig(strings.NewReader(configContent))
	if err != nil {
		return -1, fmt.Errorf("decode config error: %w", err)
	}

	// Strip inbounds, router (geoip/geosite), fakedns, stats, policy & log so ephemeral probes
	// never collide on TUN/ports, never allocate 65K FakeDNS pools, and never dial via DIRECT_ALL.
	rawConfig.InboundConfigs = nil
	rawConfig.RouterConfig = nil
	rawConfig.FakeDNS = nil
	rawConfig.Stats = nil
	rawConfig.Policy = nil
	rawConfig.LogConfig = nil

	coreConfig, err := rawConfig.Build()
	if err != nil {
		return -1, fmt.Errorf("build core config error: %w", err)
	}

	server, err := core.New(coreConfig)
	if err != nil {
		return -1, fmt.Errorf("new core error: %w", err)
	}
	defer server.Close()

	if err := server.Start(); err != nil {
		return -1, fmt.Errorf("start core error: %w", err)
	}

	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, portStr, splitErr := net.SplitHostPort(addr)
			if splitErr != nil {
				return nil, splitErr
			}
			portNum, convErr := strconv.Atoi(portStr)
			if convErr != nil || portNum <= 0 || portNum > 65535 {
				return nil, fmt.Errorf("invalid port: %s", portStr)
			}
			dest := xnet.TCPDestination(xnet.ParseAddress(host), xnet.Port(portNum))
			return core.Dial(ctx, server, dest)
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: transport,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", testURL, nil)
	if err != nil {
		return -1, err
	}

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return -1, fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	duration := time.Since(start).Milliseconds()
	if duration <= 0 {
		duration = 1
	}
	return duration, nil
}

// DecryptAge decrypts an AGE-encrypted subscription payload (ASCII-armored or binary)
// using one or more newline-separated secret keys (supports both post-quantum AGE-SECRET-KEY-PQ-1...
// and classic X25519 AGE-SECRET-KEY-1... identities).
func DecryptAge(ciphertext []byte, secretKeys string) ([]byte, error) {
	trimmedKeys := strings.TrimSpace(secretKeys)
	if trimmedKeys == "" {
		return nil, errors.New("empty age secret key")
	}
	identities, err := age.ParseIdentities(strings.NewReader(trimmedKeys))
	if err != nil {
		return nil, fmt.Errorf("invalid age secret key: %w", err)
	}
	if len(identities) == 0 {
		return nil, errors.New("no valid age identities found")
	}

	trimmedData := bytes.TrimSpace(ciphertext)
	var src io.Reader = bytes.NewReader(ciphertext)
	if bytes.HasPrefix(trimmedData, []byte(armor.Header)) {
		src = armor.NewReader(bytes.NewReader(trimmedData))
	}

	decReader, err := age.Decrypt(src, identities...)
	if err != nil {
		return nil, fmt.Errorf("age decrypt failed: %w", err)
	}

	// Cap decrypted subscription size at 16 MiB to prevent OOM on hostile payloads
	const maxPlaintext = 16 * 1024 * 1024
	out, err := io.ReadAll(io.LimitReader(decReader, maxPlaintext+1))
	if err != nil {
		return nil, fmt.Errorf("age read failed: %w", err)
	}
	if len(out) > maxPlaintext {
		return nil, errors.New("decrypted subscription exceeds 16 MiB limit")
	}
	return out, nil
}

// GenerateAgeKeyPair generates a new AGE keypair and returns "publicKey\nsecretKey".
// When postQuantum is true, generates a hybrid ML-KEM-768 + X25519 keypair (age1pq1... / AGE-SECRET-KEY-PQ-1...).
// When false, generates a classic X25519 keypair (age1... / AGE-SECRET-KEY-1...).
func GenerateAgeKeyPair(postQuantum bool) (string, error) {
	if postQuantum {
		id, err := age.GenerateHybridIdentity()
		if err != nil {
			return "", fmt.Errorf("generate pq age identity: %w", err)
		}
		return id.Recipient().String() + "\n" + id.String(), nil
	}
	id, err := age.GenerateX25519Identity()
	if err != nil {
		return "", fmt.Errorf("generate x25519 age identity: %w", err)
	}
	return id.Recipient().String() + "\n" + id.String(), nil
}
