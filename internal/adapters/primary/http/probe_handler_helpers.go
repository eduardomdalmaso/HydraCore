package http

import (
	"fmt"
	"net/url"
	"strings"
)

func applyEphemeralAuth(rawURL, user, pass string) string {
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

func deriveSubstreamURL(mainURL string) string {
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

func candidateRTSPURLsForHost(ip string, port int, user, pass string) []string {
	if port <= 0 || port == 2020 || port == 80 || port == 8000 || port == 8899 {
		port = 554
	}
	var out []string
	for _, p := range []string{"/stream1", "/cam/realmonitor?channel=1&subtype=0", "/Streaming/Channels/101", "/live/ch0", "/"} {
		u := applyEphemeralAuth(fmt.Sprintf("rtsp://%s:%d%s", ip, port, p), user, pass)
		out = append(out, u)
	}
	return out
}

