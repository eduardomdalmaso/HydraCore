package gpu

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type netSample struct {
	rxBytes uint64
	txBytes uint64
	at      time.Time
}

var (
	netMu      sync.Mutex
	lastSample *netSample
)

// getNetworkBandwidth returns (rxMbps, txMbps, linkMbps, usagePct) from /proc/net/dev.
func getNetworkBandwidth() (float64, float64, float64, float64) {
	linkMbps := resolveLinkSpeedMbps()
	data, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return 0, 0, linkMbps, 0
	}

	var rxTotal, txTotal uint64
	for _, line := range strings.Split(string(data), "\n") {
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		iface := strings.TrimSpace(line[:colon])
		if iface == "" || iface == "lo" {
			continue
		}
		fields := strings.Fields(line[colon+1:])
		if len(fields) < 9 {
			continue
		}
		rx, err1 := strconv.ParseUint(fields[0], 10, 64)
		tx, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 == nil && err2 == nil {
			rxTotal += rx
			txTotal += tx
		}
	}

	now := time.Now()
	netMu.Lock()
	defer netMu.Unlock()

	if lastSample == nil {
		lastSample = &netSample{rxBytes: rxTotal, txBytes: txTotal, at: now}
		return 0, 0, linkMbps, 0
	}

	elapsed := now.Sub(lastSample.at).Seconds()
	if elapsed <= 0.05 {
		return 0, 0, linkMbps, 0
	}

	var rxDelta, txDelta uint64
	if rxTotal >= lastSample.rxBytes {
		rxDelta = rxTotal - lastSample.rxBytes
	}
	if txTotal >= lastSample.txBytes {
		txDelta = txTotal - lastSample.txBytes
	}
	lastSample = &netSample{rxBytes: rxTotal, txBytes: txTotal, at: now}

	rxMbps := math.Round((float64(rxDelta)*8.0)/(elapsed*1e6)*100) / 100
	txMbps := math.Round((float64(txDelta)*8.0)/(elapsed*1e6)*100) / 100
	peakMbps := math.Max(rxMbps, txMbps)
	usagePct := 0.0
	if linkMbps > 0 {
		usagePct = math.Round(math.Min(100, (peakMbps/linkMbps)*100)*10) / 10
	}
	return rxMbps, txMbps, linkMbps, usagePct
}

func resolveLinkSpeedMbps() float64 {
	if raw := strings.TrimSpace(os.Getenv("NET_LINK_MBPS")); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 {
			return v
		}
	}
	entries, err := os.ReadDir("/sys/class/net")
	if err == nil {
		var maxSpeed float64
		for _, e := range entries {
			if e.Name() == "lo" {
				continue
			}
			b, err := os.ReadFile(filepath.Join("/sys/class/net", e.Name(), "speed"))
			if err != nil {
				continue
			}
			if v, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64); err == nil && v > maxSpeed {
				maxSpeed = v
			}
		}
		if maxSpeed > 0 {
			return maxSpeed
		}
	}
	return 1000.0
}
