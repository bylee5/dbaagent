//go:build !linux

package server

import (
	"errors"
	"net/http"
)

// peerUser: only Linux can ask the kernel who is on the other end of a unix socket.
// Elsewhere (developer machines) the identity comes from insecure_dev_operator.
func (s *Server) peerUser(_ *http.Request) (string, error) {
	if s.cfg.InsecureDevOperator != "" {
		return s.cfg.InsecureDevOperator, nil
	}
	return "", errors.New("peer credentials are only supported on Linux; set insecure_dev_operator for development")
}

func restrictSocket(_, _ string) error { return nil }
