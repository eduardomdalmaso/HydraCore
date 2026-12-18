package onvif

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"hydrastream/internal/adapters/secondary/proc"
	"hydrastream/internal/domain"
)

var ipv4Re = regexp.MustCompile(`\b(\d{1,3}\.\d{1,3}\.\d{1,3})\.(\d{1,3})\b`)

// scanLANRTSPAndONVIF discovers RTSP (:554) & ONVIF (:2020/:8899/:8000/:80) cameras even across WSL2 NAT.
func scanLANRTSPAndONVIF(ctx context.Context, budget time.Duration) []domain.ONVIFDevice {
	subnets, localIPs, priorityIPs := collectLANTargets()
	if len(subnets) == 0 && len(priorityIPs) == 0 {
		return nil
	}

	seenCandidate := make(map[string]bool)
	var orderedIPs []string
	for _, ip := range priorityIPs {
		if !localIPs[ip] && !seenCandidate[ip] {
			seenCandidate[ip] = true
			orderedIPs = append(orderedIPs, ip)
		}
	}
	for _, prefix := range subnets {
		for host := 1; host <= 254; host++ {
			ip := fmt.Sprintf("%s.%d", prefix, host)
			if !localIPs[ip] && !seenCandidate[ip] {
				seenCandidate[ip] = true
				orderedIPs = append(orderedIPs, ip)
			}
		}
	}

	scanCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	jobs := make(chan string, len(orderedIPs))
	for _, ip := range orderedIPs {
		jobs <- ip
	}
	close(jobs)

	var (
		mu      sync.Mutex
		devices []domain.ONVIFDevice
		wg      sync.WaitGroup
	)

	workers := 32
	if len(orderedIPs) < workers {
		workers = len(orderedIPs)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ip := range jobs {
				if scanCtx.Err() != nil {
					return
				}
				if dev := probeHostRTSPOrONVIF(scanCtx, ip); dev != nil {
					mu.Lock()
					devices = append(devices, *dev)
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return devices
}

func probeHostRTSPOrONVIF(ctx context.Context, ip string) *domain.ONVIFDevice {
	dialer := net.Dialer{Timeout: 550 * time.Millisecond}
	rtspConn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip, "554"))
	if err != nil {
		return nil
	}
	_ = rtspConn.SetDeadline(time.Now().Add(650 * time.Millisecond))
	_, _ = fmt.Fprintf(rtspConn, "OPTIONS rtsp://%s:554/ RTSP/1.0\r\nCSeq: 1\r\n\r\n", ip)
	buf := make([]byte, 256)
	n, _ := rtspConn.Read(buf)
	_ = rtspConn.Close()
	if n > 0 && !strings.Contains(strings.ToUpper(string(buf[:n])), "RTSP/") {
		return nil
	}

	onvifPort := 80
	mfg := "RTSP / ONVIF"
	rtspPath := "/live/ch0"
	for _, p := range []int{2020, 8899, 8000, 80, 8080} {
		c, errP := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", ip, p), 350*time.Millisecond)
		if errP == nil {
			_ = c.Close()
			onvifPort = p
			if p == 2020 {
				mfg = "TP-Link Tapo"
				rtspPath = "/stream1"
			}
			break
		}
	}

	cleanIP := strings.ReplaceAll(ip, ".", "_")
	return &domain.ONVIFDevice{
		DeviceID:     fmt.Sprintf("onvif_%s_%d", cleanIP, onvifPort),
		Name:         fmt.Sprintf("%s (%s)", mfg, ip),
		Manufacturer: mfg,
		Model:        "RTSP Network Camera",
		IPAddress:    ip,
		Port:         onvifPort,
		XAddr:        fmt.Sprintf("http://%s:%d/onvif/device_service", ip, onvifPort),
		RTSPURL:      fmt.Sprintf("rtsp://%s:554%s", ip, rtspPath),
		DiscoveredAt: time.Now(),
	}
}

func collectLANTargets() ([]string, map[string]bool, []string) {
	subnetSet := make(map[string]bool)
	localIPs := make(map[string]bool)
	var priority []string

	for _, t := range getActiveIPv4Interfaces() {
		s := t.ip.String()
		localIPs[s] = true
		if isPhysicalLANPrefix(s) {
			subnetSet[s[:strings.LastIndex(s, ".")]] = true
		}
	}

	if _, err := os.Stat("/mnt/c/Windows/System32/ipconfig.exe"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		cmd := exec.CommandContext(ctx, "/mnt/c/Windows/System32/ipconfig.exe")
		proc.SetHideWindow(cmd)
		if out, errOut := cmd.Output(); errOut == nil {
			for _, m := range ipv4Re.FindAllStringSubmatch(string(out), -1) {
				full := m[1] + "." + m[2]
				if isPhysicalLANPrefix(full) && m[2] != "255" && m[2] != "1" {
					localIPs[full] = true
					subnetSet[m[1]] = true
				}
			}
		}
		cancel()

		ctx2, cancel2 := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		arpCmd := exec.CommandContext(ctx2, "/mnt/c/Windows/System32/arp.exe", "-a")
		proc.SetHideWindow(arpCmd)
		if out, errOut := arpCmd.Output(); errOut == nil {
			for _, m := range ipv4Re.FindAllStringSubmatch(string(out), -1) {
				full := m[1] + "." + m[2]
				if subnetSet[m[1]] && m[2] != "255" {
					priority = append(priority, full)
				}
			}
		}
		cancel2()
	}

	var subnets []string
	for k := range subnetSet {
		subnets = append(subnets, k)
	}
	return subnets, localIPs, priority
}

func isPhysicalLANPrefix(ip string) bool {
	if strings.HasPrefix(ip, "192.168.") {
		return true
	}
	if strings.HasPrefix(ip, "10.") && !strings.HasPrefix(ip, "10.255.") {
		return true
	}
	return false
}
