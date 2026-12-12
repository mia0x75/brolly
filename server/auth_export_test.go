package server

import (
	"net/http"
	"net/http/httptest"

	"github.com/mia0x75/brolly/config"
)

func NewAuthTestHandler(cfg *config.Config, seed int) (http.Handler, func() int) {
	service := newAuthService(cfg)
	for range seed {
		service.startSession(httptest.NewRecorder(), cfg.Auth, false)
	}

	return authTestHandler(service), func() int {
		service.mu.Lock()
		defer service.mu.Unlock()

		return len(service.sessions)
	}
}
