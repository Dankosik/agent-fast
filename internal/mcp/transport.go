package mcp

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
)

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
}

func (s *Server) sendResult(id json.RawMessage, result any) error {
	return s.sendOutgoing(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func (s *Server) sendError(id json.RawMessage, code int, message string) error {
	return s.sendOutgoing(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: message},
	})
}

func (s *Server) sendOutgoing(payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.out == nil {
		return errors.New("output stream not attached")
	}
	if s.useContentLength {
		header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(data))
		if _, err := io.WriteString(s.out, header); err != nil {
			return err
		}
		_, err = s.out.Write(data)
		return err
	}
	data = append(data, '\n')
	_, err = s.out.Write(data)
	return err
}

// readFrame reads either a Content-Length framed payload or a single NDJSON line.
func readFrame(br *bufio.Reader) ([]byte, bool, error) {
	for {
		line, err := br.ReadString('\n')
		if err != nil && len(line) == 0 {
			return nil, false, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if err != nil {
				return nil, false, err
			}
			continue
		}
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			return []byte(trimmed), false, nil
		}
		// Header-based Content-Length framing
		contentLen := -1
		curLine := trimmed
		for {
			lower := strings.ToLower(curLine)
			if strings.HasPrefix(lower, "content-length:") {
				v := strings.TrimSpace(curLine[len("content-length:"):])
				if n, pErr := strconv.Atoi(v); pErr == nil {
					contentLen = n
				}
			}
			next, rErr := br.ReadString('\n')
			if rErr != nil && len(next) == 0 {
				return nil, true, rErr
			}
			curLine = strings.TrimSpace(next)
			if curLine == "" {
				break
			}
		}
		if contentLen < 0 || contentLen > 64*1024*1024 {
			return nil, true, fmt.Errorf("invalid Content-Length: %d", contentLen)
		}
		body := make([]byte, contentLen)
		if _, err := io.ReadFull(br, body); err != nil {
			return nil, true, err
		}
		return body, true, nil
	}
}

func fileURIToPath(rawURI string) string {
	u, err := url.Parse(strings.TrimSpace(rawURI))
	if err != nil || u.Scheme != "file" {
		return ""
	}
	p, err := url.PathUnescape(u.Path)
	if err != nil {
		return ""
	}
	return filepath.Clean(p)
}
