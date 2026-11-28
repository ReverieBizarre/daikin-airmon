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

// Discover scans the /24 subnet derived from lastHost (defaulting to 192.168.1.)
// and returns the first IP whose /api/v1/info reports targetDeviceID.
func Discover(ctx context.Context, lastHost, targetDeviceID string) (string, error) {
	if targetDeviceID == "" {
		return "", fmt.Errorf("empty target device_id")
	}
	prefix := subnetPrefix(lastHost)
	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	client := NewClient(800 * time.Millisecond)
	jobs := make(chan string, 254)
	for i := 1; i <= 254; i++ {
		jobs <- fmt.Sprintf("%s%d", prefix, i)
	}
	close(jobs)

	var (
		found   string
		once    sync.Once
		wg      sync.WaitGroup
		workers = 32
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
