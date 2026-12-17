package ingest

import (
	"bufio"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

func sendRTSPRequest(w io.Writer, method, uri string, cseq int, extraHeaders string) error {
	cleanHeaders := strings.TrimRight(extraHeaders, "\r\n")
	if cleanHeaders != "" {
		cleanHeaders += "\r\n"
	}
	req := fmt.Sprintf("%s %s RTSP/1.0\r\nCSeq: %d\r\nUser-Agent: HydraStream/1.0\r\n%s\r\n", method, uri, cseq, cleanHeaders)
	_, err := w.Write([]byte(req))
	return err
}

func readRTSPMessage(br *bufio.Reader) (headers string, body []byte, err error) {
	var resp strings.Builder
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return "", nil, err
		}
		resp.WriteString(line)
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	headers = resp.String()

	contentLenStr := extractHeader(headers, "Content-Length")
	if contentLenStr != "" {
		if clen, err := strconv.Atoi(contentLenStr); err == nil && clen > 0 {
			body = make([]byte, clen)
			if _, err := io.ReadFull(br, body); err != nil {
				return headers, nil, err
			}
		}
	}

	return headers, body, nil
}

func parseSessionTimeout(sessionRaw string) time.Duration {
	lower := strings.ToLower(sessionRaw)
	idx := strings.Index(lower, "timeout=")
	if idx == -1 {
		return 0 // No explicit session timeout; rely on active TCP RTP flow
	}
	sub := lower[idx+len("timeout="):]
	if semi := strings.Index(sub, ";"); semi != -1 {
		sub = sub[:semi]
	}
	sec, err := strconv.Atoi(strings.TrimSpace(sub))
	if err != nil || sec <= 0 {
		return 0
	}
	if sec > 15 {
		return time.Duration(sec-10) * time.Second
	}
	return time.Duration(sec) * time.Second
}

func firstStatusLine(headers string) string {
	for _, l := range strings.Split(headers, "\r\n") {
		if strings.TrimSpace(l) != "" {
			return strings.TrimSpace(l)
		}
	}
	return "empty response"
}

func extractHeaderRaw(resp, headerName string) string {
	lines := strings.Split(resp, "\r\n")
	prefix := strings.ToLower(headerName) + ":"
	for _, l := range lines {
		if strings.HasPrefix(strings.ToLower(l), prefix) {
			return strings.TrimSpace(l[len(prefix):])
		}
	}
	return ""
}

func extractVideoTrackURL(rawURI, contentBase, sdpBody string) string {
	base := rawURI
	if contentBase != "" {
		base = contentBase
	}
	if sdpBody == "" {
		if strings.Contains(base, "?") {
			return strings.TrimSuffix(base, "/") + "/track1"
		}
		return fmt.Sprintf("%s/track1", strings.TrimSuffix(base, "/"))
	}

	lines := strings.Split(sdpBody, "\n")
	inVideo := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "m=video") {
			inVideo = true
			continue
		}
		if inVideo && strings.HasPrefix(line, "m=") {
			break
		}
		if inVideo && strings.HasPrefix(line, "a=control:") {
			track := strings.TrimSpace(strings.TrimPrefix(line, "a=control:"))
			if strings.HasPrefix(track, "rtsp://") {
				return track
			}
			if track == "*" || track == "" {
				return rawURI
			}
			return fmt.Sprintf("%s/%s", strings.TrimSuffix(base, "/"), strings.TrimPrefix(track, "/"))
		}
	}

	return fmt.Sprintf("%s/track1", strings.TrimSuffix(base, "/"))
}

func extractHeader(resp, headerName string) string {
	lines := strings.Split(resp, "\r\n")
	prefix := strings.ToLower(headerName) + ":"
	for _, l := range lines {
		if strings.HasPrefix(strings.ToLower(l), prefix) {
			val := strings.TrimSpace(strings.TrimPrefix(l, l[:len(prefix)]))
			if idx := strings.Index(val, ";"); idx != -1 {
				val = val[:idx]
			}
			return val
		}
	}
	return ""
}

func extractParam(header, param string) string {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(strings.ToLower(part), strings.ToLower(param)+"=") {
			val := strings.TrimPrefix(part, part[:len(param)+1])
			return strings.Trim(val, "\"")
		}
		if strings.Contains(strings.ToLower(part), strings.ToLower(param)+"=") {
			idx := strings.Index(strings.ToLower(part), strings.ToLower(param)+"=")
			sub := part[idx+len(param)+1:]
			if comma := strings.Index(sub, ","); comma != -1 {
				sub = sub[:comma]
			}
			return strings.Trim(strings.TrimSpace(sub), "\"")
		}
	}
	return ""
}

func md5Hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

func buildAuthHeader(challenge, method, uri, username, password string) string {
	if username == "" || challenge == "" {
		return ""
	}
	if strings.Contains(strings.ToLower(challenge), "digest") {
		realm := extractParam(challenge, "realm")
		nonce := extractParam(challenge, "nonce")
		if realm != "" && nonce != "" {
			ha1 := md5Hex(fmt.Sprintf("%s:%s:%s", username, realm, password))
			ha2 := md5Hex(fmt.Sprintf("%s:%s", method, uri))
			response := md5Hex(fmt.Sprintf("%s:%s:%s", ha1, nonce, ha2))
			return fmt.Sprintf("Authorization: Digest username=\"%s\", realm=\"%s\", nonce=\"%s\", uri=\"%s\", response=\"%s\"", username, realm, nonce, uri, response)
		}
	}
	if strings.Contains(strings.ToLower(challenge), "basic") {
		cred := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
		return fmt.Sprintf("Authorization: Basic %s", cred)
	}
	return ""
}
