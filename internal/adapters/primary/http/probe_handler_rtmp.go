package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"hydrastream/internal/adapters/secondary/proc"
)

func (h *Handler) probeRTMP(w http.ResponseWriter, req StreamProbeRequest) {
	host := req.IPAddress
	port := req.Port
	if host == "" && req.URL != "" {
		if u, err := url.Parse(req.URL); err == nil {
			host = u.Hostname()
			if p := u.Port(); p != "" {
				fmt.Sscanf(p, "%d", &port)
			}
		}
	}
	if host == "" {
		host = "127.0.0.1"
	}
	if port <= 0 {
		port = 1935
	}

	if err := isBlockedIPTarget(host); err != nil {
		_ = json.NewEncoder(w).Encode(StreamProbeResponse{
			Online: false,
			Error:  fmt.Sprintf("Bloqueio de Segurança: %v", err),
		})
		return
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	start := time.Now()
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		_ = json.NewEncoder(w).Encode(StreamProbeResponse{
			Online:    false,
			LatencyMs: time.Since(start).Milliseconds(),
			Error:     fmt.Sprintf("Falha ao conectar na porta RTMP %s: servidor offline", addr),
		})
		return
	}
	defer conn.Close()

	rtmpURL := req.URL
	if rtmpURL == "" {
		rtmpURL = fmt.Sprintf("rtmp://%s", addr)
	}
	codec, res, fps, ok := probeRTMPWithFFprobe(rtmpURL)
	if !ok {
		_ = json.NewEncoder(w).Encode(StreamProbeResponse{
			Online:    false,
			LatencyMs: time.Since(start).Milliseconds(),
			FPS:       0,
			Error:     fmt.Sprintf("Porta RTMP %s acessível, mas nenhum fluxo ativo encontrado", addr),
		})
		return
	}

	_ = json.NewEncoder(w).Encode(StreamProbeResponse{
		Online:     true,
		LatencyMs:  time.Since(start).Milliseconds(),
		Codec:      codec,
		Resolution: res,
		FPS:        fps,
	})
}

func probeRTMPWithFFprobe(rtmpURL string) (codec, res string, fps int, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, proc.GetFFprobePath(),
		"-v", "error",
		"-select_streams", "v:0",
		"-show_entries", "stream=codec_name,width,height,r_frame_rate",
		"-of", "csv=p=0",
		rtmpURL,
	)
	proc.SetHideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return "", "", 0, false
	}

	parts := strings.Split(strings.TrimSpace(string(out)), ",")
	if len(parts) < 3 || parts[0] == "" {
		return "", "", 0, false
	}

	c := strings.ToLower(parts[0])
	if strings.Contains(c, "hevc") || strings.Contains(c, "265") {
		codec = "H.265 (HEVC)"
	} else {
		codec = strings.ToUpper(parts[0])
	}
	res = fmt.Sprintf("%sx%s", parts[1], parts[2])
	fps = 30
	if len(parts) >= 4 && parts[3] != "" {
		var num, den int
		if n, _ := fmt.Sscanf(parts[3], "%d/%d", &num, &den); n == 2 && den > 0 {
			fps = num / den
		}
	}
	return codec, res, fps, true
}
