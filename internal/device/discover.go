package device

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

var ErrNotFound = errors.New("device not found on subnet")

// Discover scans the /24 subnet derived from lastHost plus active local RFC1918 /24 subnets
// (so router/subnet changes are recovered automatically), returning the first IP matching targetDeviceID.
func Discover(ctx context.Context, lastHost, targetDeviceID string) (string, error) {
	if targetDeviceID == "" {
		return "", fmt.Errorf("empty target device_id")
	}
	prefixes := candidateSubnets(lastHost)
	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	client := NewClient(1500 * time.Millisecond)
	jobs := make(chan string, len(prefixes)*254)
	for _, prefix := range prefixes {
		for i := 1; i <= 254; i++ {
			jobs <- fmt.Sprintf("%s%d", prefix, i)
		}
	}
	close(jobs)

	var (
		found   string
		once    sync.Once
		wg      sync.WaitGroup
		workers = 48
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ip := range jobs {
				if scanCtx.Err() != nil {
					return
				}
				id, _, err := client.FetchInfo(scanCtx, ip)
				if err == nil && strings.EqualFold(id, targetDeviceID) {
					once.Do(func() {
						found = ip
						cancel()
					})
					return
				}
			}
		}()
	}
	wg.Wait()
	if found == "" {
		return "", ErrNotFound
	}
	return found, nil
}

func candidateSubnets(lastHost string) []string {
	seen := make(map[string]bool)
	var out []string
	addPrefix := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}

	// Prioritize active local 192.168.x.x subnets first (most common home LAN after router swap).
	ifaces, err := net.Interfaces()
	if err == nil {
		var otherRFC1918 []string
		for _, ifc := range ifaces {
			if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
				continue
			}
			lowName := strings.ToLower(ifc.Name)
			if strings.Contains(lowName, "vethernet") || strings.Contains(lowName, "wsl") ||
				strings.Contains(lowName, "tailscale") || strings.Contains(lowName, "tap") ||
				strings.Contains(lowName, "tun") || strings.Contains(lowName, "docker") {
				continue
			}
			addrs, err := ifc.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				ipNet, ok := a.(*net.IPNet)
				if !ok {
					continue
				}
				ip4 := ipNet.IP.To4()
				if ip4 == nil || ip4.IsLinkLocalUnicast() || ip4.IsLoopback() {
					continue
				}
				prefix := fmt.Sprintf("%d.%d.%d.", ip4[0], ip4[1], ip4[2])
				if ip4[0] == 192 && ip4[1] == 168 {
					addPrefix(prefix)
				} else if ip4[0] == 10 || (ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31) {
					otherRFC1918 = append(otherRFC1918, prefix)
				}
			}
		}
		for _, p := range otherRFC1918 {
			addPrefix(p)
		}
	}

	addPrefix(subnetPrefix(lastHost))
	if len(out) > 4 {
		out = out[:4]
	}
	return out
}

func subnetPrefix(lastHost string) string {
	host := lastHost
	if h, _, err := net.SplitHostPort(lastHost); err == nil {
		host = h
	}
	ip := net.ParseIP(host).To4()
	if ip == nil {
		return "192.168.1."
	}
	return fmt.Sprintf("%d.%d.%d.", ip[0], ip[1], ip[2])
}
