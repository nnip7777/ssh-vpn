package tun

import (
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	"go.uber.org/zap"
)

type RouteManager struct {
	savedRoutes []SavedRoute
	ifaceName   string
	subnet      string
	serverAddr  string
	logger      *zap.Logger
	mu          sync.Mutex
}

type SavedRoute struct {
	Dest   string
	Gw     string
	Flags  string
	IfName string
}

func NewRouteManager(ifaceName, subnet, serverAddr string, logger *zap.Logger) *RouteManager {
	return &RouteManager{
		ifaceName:  ifaceName,
		subnet:     subnet,
		serverAddr: serverAddr,
		logger:     logger,
	}
}

func (rm *RouteManager) SaveAndSetup() error {
	rm.mu.Lock()
	defer rm.mu.Unlock()

	// Cleanup FIRST: stale routes from a previous run (crash, zombie process,
	// gateway change) must be gone before saveRoutes captures the table and
	// before addVPNRoutes hits "File exists" (A3 — restart used to keep the
	// old blackhole and only a reboot fixed it).
	rm.cleanupStale()

	rm.logger.Info("saving current routes")
	if err := rm.saveRoutes(); err != nil {
		rm.logger.Warn("failed to save routes", zap.Error(err))
	}

	rm.logger.Info("adding VPN routes")
	if err := rm.addVPNRoutes(); err != nil {
		return fmt.Errorf("failed to add VPN routes: %w", err)
	}

	return nil
}

func (rm *RouteManager) Restore() {
	rm.mu.Lock()
	defer rm.mu.Unlock()

	rm.logger.Info("removing VPN routes")
	rm.removeVPNRoutes()

	rm.logger.Info("restoring saved routes")
	rm.restoreRoutes()
}

// parseNetstatRoutes parses `netstat -nr` output into SavedRoute entries.
// Skips headers, default, lo0 and IPv6 lines.
func parseNetstatRoutes(out string) []SavedRoute {
	var routes []SavedRoute
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Internet:") || strings.HasPrefix(line, "Destination") ||
			strings.HasPrefix(line, "default") || strings.Contains(line, "lo0") ||
			strings.Contains(line, ":") { // inet6 rows / link# in dest
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		routes = append(routes, SavedRoute{
			Dest:   fields[0],
			Gw:     fields[1],
			Flags:  fields[2],
			IfName: fields[len(fields)-1],
		})
	}
	return routes
}

func (rm *RouteManager) saveRoutes() error {
	out, err := exec.Command("netstat", "-nr").CombinedOutput()
	if err != nil {
		return err
	}

	// Reset: SaveAndSetup also runs on every reconnect — without this the
	// list grew (and re-captured the host-route) on each call.
	rm.savedRoutes = nil

	for _, route := range parseNetstatRoutes(string(out)) {
		if strings.Contains(route.IfName, "utun") {
			continue
		}
		rm.savedRoutes = append(rm.savedRoutes, route)
	}

	rm.logger.Info("saved routes", zap.Int("count", len(rm.savedRoutes)))
	return nil
}

// liveInterfaceSet returns the set of interface names currently present
// (`ifconfig -l`).
func liveInterfaceSet() map[string]bool {
	out, err := exec.Command("ifconfig", "-l").CombinedOutput()
	live := map[string]bool{}
	if err != nil {
		return live
	}
	for _, name := range strings.Fields(string(out)) {
		live[name] = true
	}
	return live
}

// expandDest converts a netstat destination ("192.168.1", "10", "0/1",
// "192.168.1.5") into (ip, prefix, isHost, ok) for `route add/delete`.
func expandDest(dest string) (string, int, bool, bool) {
	if dest == "" || dest == "default" || strings.Contains(dest, ":") {
		return "", 0, false, false
	}
	isHost := false
	base := dest
	prefix := 0
	if idx := strings.Index(dest, "/"); idx >= 0 {
		p, err := strconv.Atoi(dest[idx+1:])
		if err != nil {
			return "", 0, false, false
		}
		prefix = p
		base = dest[:idx]
	} else {
		octets := strings.Split(dest, ".")
		if len(octets) > 4 {
			return "", 0, false, false
		}
		if len(octets) == 4 {
			isHost = true
		} else {
			prefix = 8 * len(octets)
		}
	}
	octets := strings.Split(base, ".")
	if len(octets) > 4 {
		return "", 0, false, false
	}
	for _, o := range octets {
		n, err := strconv.Atoi(o)
		if err != nil || n < 0 || n > 255 {
			return "", 0, false, false
		}
	}
	for len(octets) < 4 {
		octets = append(octets, "0")
	}
	return strings.Join(octets, "."), prefix, isHost, true
}

func routeDeleteCmd(dest string) []string {
	ip, prefix, isHost, ok := expandDest(dest)
	if !ok {
		return nil
	}
	if isHost {
		return []string{"route", "-n", "delete", "-host", ip}
	}
	return []string{"route", "-n", "delete", "-net", fmt.Sprintf("%s/%d", ip, prefix)}
}

// cleanupStale removes VPN routes left behind by a previous run and logs
// everything it finds (startup diagnostics): a stale -host route to the
// server (gateway changed) blackholed SSH until a reboot; stale /1 routes
// from a dead process hijacked all traffic. Routes belonging to a foreign
// live tunnel (e.g. WireGuard) are only reported, never touched.
func (rm *RouteManager) cleanupStale() {
	out, err := exec.Command("netstat", "-nr").CombinedOutput()
	if err != nil {
		rm.logger.Warn("stale-route scan failed", zap.Error(err))
		return
	}
	all := parseNetstatRoutes(string(out))
	live := liveInterfaceSet()

	subnetIP, subnetPrefix, _, subnetOK := expandDest(rm.subnet)

	found := 0
	for _, r := range all {
		reason := ""
		ip, prefix, isHost, ok := expandDest(r.Dest)
		switch {
		case rm.serverAddr != "" && r.Dest == rm.serverAddr:
			// Our signature route — always refresh (gateway may have changed).
			reason = "server host-route from previous run"
		case ok && !isHost && (r.Dest == "0/1" || r.Dest == "0.0.0.0/1" || r.Dest == "128.0.0.0/1") &&
			(ip == "0.0.0.0" && prefix == 1 || ip == "128.0.0.0" && prefix == 1):
			// Split-tunnel signature. Only ours if the interface is gone;
			// a live utun means another tunnel (WireGuard etc.) — report only.
			if r.IfName != "" && !live[r.IfName] {
				reason = "split-route via dead interface"
			} else {
				rm.logger.Warn("foreign tunnel split-route present — not touching",
					zap.String("dest", r.Dest), zap.String("if", r.IfName))
				continue
			}
		case subnetOK && ok && !isHost && ip == subnetIP && prefix == subnetPrefix:
			if r.IfName != "" && !live[r.IfName] {
				reason = "subnet route via dead interface"
			} else {
				rm.logger.Warn("foreign tunnel subnet-route present — not touching",
					zap.String("dest", r.Dest), zap.String("if", r.IfName))
				continue
			}
		default:
			continue
		}

		found++
		rm.logger.Warn("stale VPN route found — removing",
			zap.String("dest", r.Dest), zap.String("gw", r.Gw),
			zap.String("if", r.IfName), zap.String("reason", reason))
		if cmd := routeDeleteCmd(r.Dest); cmd != nil {
			if out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput(); err != nil {
				rm.logger.Warn("stale route delete failed",
					zap.String("cmd", strings.Join(cmd, " ")),
					zap.String("output", string(out)), zap.Error(err))
			}
		}
	}
	if found > 0 {
		rm.logger.Warn("startup route cleanup finished", zap.Int("staleRemoved", found))
	} else {
		rm.logger.Info("startup route cleanup: no stale VPN routes")
	}
}

func (rm *RouteManager) getDefaultGateway() string {
	out, err := exec.Command("route", "-n", "get", "default").CombinedOutput()
	if err != nil {
		rm.logger.Warn("failed to get default gateway", zap.Error(err))
		return ""
	}

	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "gateway:") {
			gw := strings.TrimSpace(strings.TrimPrefix(line, "gateway:"))
			if gw != "" && gw != "link#0" {
				rm.logger.Info("detected default gateway", zap.String("gateway", gw))
				return gw
			}
		}
	}

	return ""
}

func (rm *RouteManager) addVPNRoutes() error {
	defaultGW := rm.getDefaultGateway()

	if defaultGW != "" && rm.serverAddr != "" {
		serverIP := net.ParseIP(rm.serverAddr)
		if serverIP != nil {
			rm.logger.Info("adding route for server via default gateway",
				zap.String("server", rm.serverAddr),
				zap.String("gateway", defaultGW))
			cmd := []string{"route", "-n", "add", "-host", rm.serverAddr, defaultGW}
			if out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput(); err != nil {
				rm.logger.Warn("failed to add server route",
					zap.String("cmd", strings.Join(cmd, " ")),
					zap.String("output", string(out)), zap.Error(err))
			}
		}
	}

	commands := [][]string{
		{"route", "-n", "add", "-net", "0.0.0.0/1", "-interface", rm.ifaceName},
		{"route", "-n", "add", "-net", "128.0.0.0/1", "-interface", rm.ifaceName},
	}

	for _, cmd := range commands {
		if out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput(); err != nil {
			rm.logger.Warn("route add failed", zap.String("cmd", strings.Join(cmd, " ")),
				zap.String("output", string(out)), zap.Error(err))
		}
	}

	return nil
}

func (rm *RouteManager) removeVPNRoutes() {
	commands := [][]string{
		{"route", "-n", "delete", "-net", "0.0.0.0/1"},
		{"route", "-n", "delete", "-net", "128.0.0.0/1"},
		{"route", "-n", "delete", "-net", rm.subnet},
	}

	if rm.serverAddr != "" {
		commands = append(commands, []string{"route", "-n", "delete", "-host", rm.serverAddr})
	}

	for _, cmd := range commands {
		exec.Command(cmd[0], cmd[1:]...).Run()
	}
}

func (rm *RouteManager) restoreRoutes() {
	for _, route := range rm.savedRoutes {
		ip, prefix, isHost, ok := expandDest(route.Dest)
		if !ok {
			rm.logger.Debug("skipping unparseable saved route", zap.String("dest", route.Dest))
			continue
		}
		// C11: netstat truncates destinations ("192.168.1" for /24) — the old
		// code passed the truncated form to `route add` and restore silently
		// failed. Rebuild a proper CIDR/host destination.
		var destArg string
		var cmd []string
		if isHost {
			destArg = ip
			cmd = []string{"route", "-n", "add", "-host", destArg}
		} else {
			destArg = fmt.Sprintf("%s/%d", ip, prefix)
			cmd = []string{"route", "-n", "add", "-net", destArg}
		}
		if route.Gw != "" && route.Gw != "link#0" && !strings.HasPrefix(route.Gw, "link#") {
			cmd = append(cmd, route.Gw)
		} else if route.IfName != "" {
			cmd = append(cmd, "-interface", route.IfName)
		}
		if out, err := exec.Command(cmd[0], cmd[1:]...).CombinedOutput(); err != nil {
			rm.logger.Debug("route restore failed", zap.String("cmd", strings.Join(cmd, " ")),
				zap.String("output", string(out)))
		}
	}
}
