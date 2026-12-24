package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"hydrastream/internal/adapters/secondary/netguard"
	"hydrastream/internal/adapters/secondary/proc"
	"hydrastream/internal/adapters/secondary/rust"
	"hydrastream/internal/domain"
)

func extractMediaInfoFromFFmpeg(outStr string) (codec string, resolution string, fps int) {
	codec = "H.264"
	resolution = "1920x1080 Full HD"
	fps = 30

	codecRe := regexp.MustCompile(`(?i)Video:\s*([a-zA-Z0-9_-]+)`)
	if match := codecRe.FindStringSubmatch(outStr); len(match) > 1 {
		raw := strings.ToLower(match[1])
		switch {
		case strings.Contains(raw, "h264") || strings.Contains(raw, "avc"):
			codec = "H.264"
		case strings.Contains(raw, "h265") || strings.Contains(raw, "hevc"):
			codec = "H.265 (HEVC)"
		case strings.Contains(raw, "mjpeg"):
			codec = "MJPEG"
		case strings.Contains(raw, "mpeg4"):
			codec = "MPEG-4"
		default:
			codec = strings.ToUpper(raw)
		}
	}

	resRe := regexp.MustCompile(`(?i)(\d{3,4})x(\d{3,4})`)
	if match := resRe.FindStringSubmatch(outStr); len(match) > 2 {
		w, _ := strconv.Atoi(match[1])
		h, _ := strconv.Atoi(match[2])
		if w > 0 && h > 0 {
			switch {
			case w == 1280 && h == 720:
				resolution = "1280x720 HD"
			case w == 1920 && h == 1080:
				resolution = "1920x1080 Full HD"
			case w == 2560 && h == 1440:
				resolution = "2560x1440 2K"
			case w == 3840 && h == 2160:
				resolution = "3840x2160 4K UHD"
			default:
				resolution = fmt.Sprintf("%dx%d", w, h)
			}
		}
	}

	fpsRe := regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(?:fps|tbr)`)
	if match := fpsRe.FindStringSubmatch(outStr); len(match) > 1 {
		if f, err := strconv.ParseFloat(match[1], 64); err == nil && f > 0 {
			fps = int(f + 0.5)
		}
	}

	return codec, resolution, fps
}

func detectHardwareFromRTSP(targetURL, outStr string) (brand, model string) {
	targetLower := strings.ToLower(targetURL)
	outLower := strings.ToLower(outStr)

	switch {
	case strings.Contains(targetLower, "/streaming/channels") || strings.Contains(outLower, "hikvision") || strings.Contains(outLower, "hik_"):
		return "Hikvision", "IP Camera (Hikvision Protocol)"
	case strings.Contains(targetLower, "cam/realmonitor") || strings.Contains(outLower, "dahua") || strings.Contains(outLower, "intelbras"):
		return "Intelbras / Dahua", "IP Camera (Dahua Protocol)"
	case strings.Contains(targetLower, "/stream1") || strings.Contains(targetLower, "/stream2") || strings.Contains(outLower, "tapo") || strings.Contains(outLower, "tp-link"):
		return "TP-Link Tapo", "Tapo Smart Cam"
	case strings.Contains(targetLower, "/h264preview") || strings.Contains(targetLower, "/h265preview") || strings.Contains(outLower, "reolink"):
		return "Reolink", "Reolink IP Camera"
	case strings.Contains(targetLower, "axis-media") || strings.Contains(outLower, "axis"):
		return "Axis Communications", "Axis Network Camera"
	case strings.Contains(outLower, "live555"):
		return "Generic RTSP", "LIVE555 Streaming Server"
	default:
		return "Generic RTSP", "Network Video Device"
	}
}

func (h *Handler) probeRTSP(w http.ResponseWriter, req StreamProbeRequest) {
	targetURL := req.URL
	ip := req.IPAddress
	port := req.Port

	userInsertedURL := strings.TrimSpace(req.URL) != ""
	if targetURL == "" && ip != "" {
		if port <= 0 || port == 2020 || port == 80 {
			port = 554
		}
		targetURL = fmt.Sprintf("rtsp://%s:%d/stream1", ip, port)
	}

	host := ip
	if targetURL != "" {
		if u, err := url.Parse(targetURL); err == nil {
			if h := u.Hostname(); h != "" {
				host = h
			}
			if p := u.Port(); p != "" {
				fmt.Sscanf(p, "%d", &port)
			}
		}
	}
	if port <= 0 {
		port = 554
	}
	if targetURL != "" {
		if u, err := url.Parse(targetURL); err != nil || (strings.ToLower(u.Scheme) != "rtsp" && strings.ToLower(u.Scheme) != "rtsps") {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(StreamProbeResponse{
				Online: false,
				Error:  "esquema não permitido no probe RTSP (apenas rtsp/rtsps)",
			})
			return
		}
	}
	if host == "" {
		_ = json.NewEncoder(w).Encode(StreamProbeResponse{
			Online: false,
			Error:  "Endereço IP ou URL RTSP inválida",
		})
		return
	}

	if err := isBlockedIPTarget(host); err != nil {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(StreamProbeResponse{
			Online: false,
			Error:  fmt.Sprintf("Bloqueio de Segurança: %v", err),
		})
		return
	}

	authUser := req.Username
	authPass := req.Password
	if authUser == "" && targetURL != "" {
		if u, err := url.Parse(targetURL); err == nil && u.User != nil {
			authUser = u.User.Username()
			authPass, _ = u.User.Password()
		}
	}

	// Enforce strict rtsp/rtsps scheme + single DNS resolution & IP pinning against SSRF/DNS rebinding.
	parsedTarget, parseErr := url.Parse(targetURL)
	if parseErr != nil || (strings.ToLower(parsedTarget.Scheme) != "rtsp" && strings.ToLower(parsedTarget.Scheme) != "rtsps") {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(StreamProbeResponse{
			Online: false,
			Error:  "esquema não permitido no probe RTSP (apenas rtsp/rtsps)",
		})
		return
	}
	targetScheme := strings.ToLower(parsedTarget.Scheme)
	targetHost := parsedTarget.Hostname()
	if targetHost == "" {
		targetHost = host
	}
	if targetScheme == "rtsps" {
		if _, err := netip.ParseAddr(targetHost); err != nil {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(StreamProbeResponse{
				Online: false,
				Error:  "rtsps requer endereço IP literal no probe",
			})
			return
		}
	}
	validatedAddrs, ssrfErr := netguard.MustDefaultPolicy().ResolveAndValidate(context.Background(), targetHost)
	if ssrfErr != nil || len(validatedAddrs) == 0 {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(StreamProbeResponse{
			Online: false,
			Error:  "alvo bloqueado pela política de segurança de rede (SSRF)",
		})
		return
	}
	pinnedIP := validatedAddrs[0].String()
	pinHost := func(raw string) (string, bool) {
		u, err := url.Parse(raw)
		if err != nil {
			return "", false
		}
		sc := strings.ToLower(u.Scheme)
		if sc != "rtsp" && sc != "rtsps" {
			return "", false
		}
		if p := u.Port(); p != "" {
			u.Host = net.JoinHostPort(pinnedIP, p)
		} else {
			u.Host = pinnedIP
		}
		return u.String(), true
	}

	if authUser != "" {
		targetURL = applyEphemeralAuth(targetURL, authUser, authPass)
	}
	targetURL = strings.Replace(targetURL, "%24", "$", -1)
	if pinned, ok := pinHost(targetURL); ok {
		targetURL = pinned
	} else {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(StreamProbeResponse{Online: false, Error: "alvo RTSP inválido"})
		return
	}

	start := time.Now()
	tmpFile := filepath.Join("samples", fmt.Sprintf("probe_%d.jpg", time.Now().UnixNano()))

	candidates := []string{targetURL}
	if !userInsertedURL && host != "" {
		rawCands := candidateRTSPURLsForHost(pinnedIP, port, authUser, authPass)
		candidates = candidates[:0]
		for _, c := range rawCands {
			if p, ok := pinHost(c); ok {
				candidates = append(candidates, p)
			}
		}
	}

	// Priority 1: High-Performance Native Rust Retina Client across candidate paths
	var rustRes *rust.RustProbeResult
	for _, cand := range candidates {
		if resR, errR := rust.ProbeRTSPNativeRust(cand, 2500*time.Millisecond); errR == nil && resR != nil && resR.Online {
			targetURL = cand
			rustRes = resR
			break
		}
	}
	if rustRes != nil {
		var b64Snap string
		if data, errSnap := rust.CaptureSnapshotNativeRust(targetURL, tmpFile, 4*time.Second); errSnap == nil && len(data) > 0 {
			targetStreamID := req.StreamID
			if targetStreamID == "" {
				targetStreamID = req.CameraID
			}
			_ = os.MkdirAll("samples", 0755)
			if targetStreamID != "" {
				cleanID := filepath.Base(targetStreamID)
				_ = os.WriteFile(filepath.Join("samples", fmt.Sprintf("%s.jpg", cleanID)), data, 0644)
			}
			_ = os.WriteFile(filepath.Join("samples", "latest_probe.jpg"), data, 0644)
			_ = os.Remove(tmpFile)
			b64Snap = "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data)
		}

		resp := StreamProbeResponse{
			Online:       true,
			LatencyMs:    rustRes.LatencyMs,
			Codec:        rustRes.Codec,
			Resolution:   rustRes.Resolution,
			FPS:          rustRes.FPS,
			SnapshotURL:  b64Snap,
			RTSPURL:      domain.RedactURLCredentials(targetURL),
			SubstreamURL: deriveSubstreamURL(domain.RedactURLCredentials(targetURL)),
		}
		if resp.Manufacturer == "" {
			resp.Manufacturer, resp.Model = detectHardwareFromRTSP(targetURL, "")
		}
		_ = json.NewEncoder(w).Encode(resp)
		return
	}

	// Priority 2: FFmpeg Fallback (protocol whitelist restricted to RTSP/TLS transport)
	ffmpegBin := proc.GetFFmpegPath()
	snapCmd := exec.Command(ffmpegBin, "-protocol_whitelist", "tcp,udp,rtp,rtsp,rtsps,tls", "-rtsp_transport", "tcp", "-timeout", "4000000",
		"-i", targetURL, "-update", "1", "-frames:v", "1", "-q:v", "2", "-y", tmpFile)
	proc.SetHideWindow(snapCmd)
	out, errCmd := snapCmd.CombinedOutput()
	outStr := string(out)

	if errCmd == nil {
		if data, errRead := os.ReadFile(tmpFile); errRead == nil && len(data) > 0 {
			targetStreamID := req.StreamID
			if targetStreamID == "" {
				targetStreamID = req.CameraID
			}
			_ = os.MkdirAll("samples", 0755)
			if targetStreamID != "" {
				cleanID := filepath.Base(targetStreamID)
				_ = os.WriteFile(filepath.Join("samples", fmt.Sprintf("%s.jpg", cleanID)), data, 0644)
			}
			_ = os.WriteFile(filepath.Join("samples", "latest_probe.jpg"), data, 0644)
			_ = os.Remove(tmpFile)
			b64 := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(data)
			codec, res, fps := extractMediaInfoFromFFmpeg(outStr)

			resp := StreamProbeResponse{
				Online:       true,
				LatencyMs:    time.Since(start).Milliseconds(),
				Codec:        codec,
				Resolution:   res,
				FPS:          fps,
				SnapshotURL:  b64,
				RTSPURL:      domain.RedactURLCredentials(targetURL),
				SubstreamURL: deriveSubstreamURL(domain.RedactURLCredentials(targetURL)),
			}
			if resp.Manufacturer == "" {
				resp.Manufacturer, resp.Model = detectHardwareFromRTSP(targetURL, outStr)
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
	}

	latency := time.Since(start).Milliseconds()
	if strings.Contains(outStr, "401") || strings.Contains(strings.ToLower(outStr), "unauthorized") || strings.Contains(outStr, "Authentication") {
		resp := StreamProbeResponse{
			Online:       true,
			AuthRequired: true,
			LatencyMs:    latency,
			Codec:        "H.264",
			Resolution:   "1920x1080",
			FPS:          30,
			Error:        "Autenticação RTSP necessária (401 Unauthorized). Verifique usuário e senha.",
		}

		_ = json.NewEncoder(w).Encode(resp)
		return
	}

	if strings.Contains(outStr, "404") || strings.Contains(strings.ToLower(outStr), "not found") {
		resp := StreamProbeResponse{
			Online:    false,
			LatencyMs: latency,
			Error:     "Caminho do fluxo RTSP não encontrado (404 Not Found)",
		}
		_ = json.NewEncoder(w).Encode(resp)
		return
	}

	failResp := StreamProbeResponse{
		Online:    false,
		LatencyMs: latency,
		Error:     fmt.Sprintf("Falha ao conectar via RTSP com %s (timeout ou stream offline)", host),
	}
	_ = json.NewEncoder(w).Encode(failResp)
}

