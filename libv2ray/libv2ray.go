package libv2ray

import (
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

	mobasset "golang.org/x/mobile/asset"
	// Preserve gomobile in module graph
	_ "golang.org/x/mobile/bind"

	_ "github.com/xtls/xray-core/app/stats"
	xnet "github.com/xtls/xray-core/common/net"
	corefilesystem "github.com/xtls/xray-core/common/platform/filesystem"
	"github.com/xtls/xray-core/core"
	corestats "github.com/xtls/xray-core/features/stats"
	"github.com/xtls/xray-core/infra/conf/serial"

	// Register all protocols and features for Xray-core
	_ "github.com/xtls/xray-core/main/distro/all"
)

var envMu sync.Mutex

func setTunFdEnv(fd int) {
	envMu.Lock()
	defer envMu.Unlock()
	if fd > 0 {
		fdStr := strconv.Itoa(fd)
		_ = os.Setenv("xray.tun.fd", fdStr)
		_ = os.Setenv("XRAY_TUN_FD", fdStr)
	} else {
		_ = os.Unsetenv("xray.tun.fd")
		_ = os.Unsetenv("XRAY_TUN_FD")
	}
}

func unsetTunFdEnv() {
	envMu.Lock()
	defer envMu.Unlock()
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
	corefilesystem.NewFileReader = func(path string) (io.ReadCloser, error) {
		if _, err := os.Stat(path); err == nil {
			return os.Open(path)
		}
		if envPath != "" {
			combined := filepath.Join(envPath, path)
			if _, err := os.Stat(combined); err == nil {
				return os.Open(combined)
			}
		}
		_, file := filepath.Split(path)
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
}

// NewCoreController creates a new CoreController instance
func NewCoreController(s CoreCallbackHandler) *CoreController {
	return &CoreController{
		callback: s,
	}
}

// StartLoop initializes and starts the Xray core loop with the provided JSON config
func (c *CoreController) StartLoop(configContent string, fd int) error {
	c.mu.Lock()
	if c.isRunning {
		c.mu.Unlock()
		return errors.New("core is already running")
	}

	setTunFdEnv(fd)

	rawConfig, err := serial.DecodeJSONConfig(strings.NewReader(configContent))
	if err != nil {
		unsetTunFdEnv()
		c.mu.Unlock()
		return fmt.Errorf("failed to decode config: %w", err)
	}

	coreConfig, err := rawConfig.Build()
	if err != nil {
		unsetTunFdEnv()
		c.mu.Unlock()
		return fmt.Errorf("failed to build core config: %w", err)
	}

	server, err := core.New(coreConfig)
	if err != nil {
		unsetTunFdEnv()
		c.mu.Unlock()
		return fmt.Errorf("failed to create core instance: %w", err)
	}

	if err := server.Start(); err != nil {
		_ = server.Close()
		unsetTunFdEnv()
		c.mu.Unlock()
		return fmt.Errorf("failed to start core instance: %w", err)
	}

	c.instance = server
	c.isRunning = true
	cb := c.callback
	c.mu.Unlock()

	// Invoke foreign JNI callback strictly outside c.mu to avoid re-entrant deadlock
	if cb != nil {
		cb.Startup()
	}

	return nil
}

// StopLoop gracefully terminates the Xray core instance
func (c *CoreController) StopLoop() error {
	c.mu.Lock()
	if !c.isRunning || c.instance == nil {
		c.mu.Unlock()
		return nil
	}

	err := c.instance.Close()
	c.instance = nil
	c.isRunning = false
	unsetTunFdEnv()
	cb := c.callback
	c.mu.Unlock()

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
// Returns formatted string: "tag,direction,value;tag,direction,value;"
func (c *CoreController) QueryAllOutboundTrafficStats() string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if !c.isRunning || c.instance == nil {
		return ""
	}

	statsFeature := c.instance.GetFeature(corestats.ManagerType())
	if statsFeature == nil {
		return ""
	}
	manager, ok := statsFeature.(corestats.Manager)
	if !ok {
		return ""
	}

	var sb strings.Builder
	// Visit all outbound traffic counters (format: outbound>>><tag>>>>traffic>>><downlink|uplink>)
	if visitor, ok := manager.(interface {
		VisitCounters(func(string, corestats.Counter) bool)
	}); ok {
		visitor.VisitCounters(func(name string, counter corestats.Counter) bool {
			if !strings.HasPrefix(name, "outbound>>>") {
				return true
			}
			parts := strings.Split(name, ">>>")
			if len(parts) == 4 && parts[2] == "traffic" && parts[1] != "fragment-out" {
				val := counter.Set(0)
				if val > 0 {
					sb.WriteString(fmt.Sprintf("%s,%s,%d;", parts[1], parts[3], val))
				}
			}
			return true
		})
	} else {
		for _, direction := range []string{"downlink", "uplink"} {
			counterName := fmt.Sprintf("outbound>>>proxy>>>traffic>>>%s", direction)
			counter := manager.GetCounter(counterName)
			if counter != nil {
				val := counter.Set(0)
				sb.WriteString(fmt.Sprintf("proxy,%s,%d;", direction, val))
			}
		}
	}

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
