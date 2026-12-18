package http

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"hydrastream/internal/domain"
)

func injectCredsURL(rawURL, user, pass string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || user == "" {
		return rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	u.User = url.UserPassword(user, pass)
	return u.String()
}

func deriveSubstreamURL(mainURL string, onvifDev *domain.ONVIFDevice, user, pass string) string {
	if onvifDev != nil && len(onvifDev.Profiles) >= 2 && onvifDev.Profiles[1].RTSPStream != "" {
		return injectCredsURL(onvifDev.Profiles[1].RTSPStream, user, pass)
	}
	switch {
	case strings.Contains(mainURL, "/stream1"):
		return strings.Replace(mainURL, "/stream1", "/stream2", 1)
	case strings.Contains(mainURL, "subtype=0"):
		return strings.Replace(mainURL, "subtype=0", "subtype=1", 1)
	case strings.Contains(mainURL, "/Streaming/Channels/101"):
		return strings.Replace(mainURL, "/Streaming/Channels/101", "/Streaming/Channels/102", 1)
	case strings.Contains(mainURL, "_main"):
		return strings.Replace(mainURL, "_main", "_sub", 1)
	default:
		return ""
	}
}

func candidateRTSPURLsForHost(ip string, port int, onvifDev *domain.ONVIFDevice, user, pass string) []string {
	if port <= 0 || port == 2020 || port == 80 || port == 8000 || port == 8899 {
		port = 554
	}
	var out []string
	if onvifDev != nil && onvifDev.RTSPURL != "" {
		out = append(out, injectCredsURL(onvifDev.RTSPURL, user, pass))
	}
	for _, p := range []string{"/stream1", "/cam/realmonitor?channel=1&subtype=0", "/Streaming/Channels/101", "/live/ch0", "/"} {
		u := injectCredsURL(fmt.Sprintf("rtsp://%s:%d%s", ip, port, p), user, pass)
		out = append(out, u)
	}
	return out
}

func (h *Handler) autoScanONVIF(host, user, pass string) *domain.ONVIFDevice {
	if host == "" {
		return nil
	}
	commonPorts := []int{80, 2020, 8080, 8899, 5000, 8000, 8001}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	type scanResult struct {
		dev *domain.ONVIFDevice
	}
	resChan := make(chan scanResult, len(commonPorts))

	for _, p := range commonPorts {
		go func(port int) {
			addr := net.JoinHostPort(host, strconv.Itoa(port))
			conn, err := net.DialTimeout("tcp", addr, 350*time.Millisecond)
			if err != nil {
				resChan <- scanResult{nil}
				return
			}
			_ = conn.Close()

			dev, errProbe := h.useCase.ProbeONVIFDevice(ctx, domain.ONVIFProbeRequest{
				IPAddress: host,
				Port:      port,
				Username:  user,
				Password:  pass,
			})
			if errProbe == nil && dev != nil {
				resChan <- scanResult{dev}
			} else {
				resChan <- scanResult{nil}
			}
		}(p)
	}

	for i := 0; i < len(commonPorts); i++ {
		res := <-resChan
		if res.dev != nil {
			return res.dev
		}
	}
	return nil
}

