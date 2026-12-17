package http

import (
	"context"
	"net"
	"strconv"
	"time"

	"hydrastream/internal/domain"
)

func (h *Handler) autoScanONVIF(host, user, pass string) *domain.ONVIFDevice {
	if host == "" {
		return nil
	}
	commonPorts := []int{80, 8080, 8899, 5000, 8000, 8001}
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

