package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestStatisticsOpenAPIResponseContracts(t *testing.T) {
	var contract struct {
		Paths      map[string]map[string]yaml.Node `yaml:"paths"`
		Components struct {
			Schemas map[string]struct {
				Properties map[string]yaml.Node `yaml:"properties"`
				Required   []string             `yaml:"required"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	spec, err := os.ReadFile("../docs/api/openapi.yaml")
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(spec, &contract))
	for name, payload := range map[string]any{
		"api.TopDomainEntry":  TopDomainEntry{},
		"api.TopClientEntry":  TopClientEntry{},
		"api.CleanupResponse": CleanupResponse{},
	} {
		t.Run(name, func(t *testing.T) {
			wire, err := json.Marshal(payload)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(wire, &fields))
			schema, exists := contract.Components.Schemas[name]
			require.True(t, exists, "runtime response must have an OpenAPI schema")
			for field := range fields {
				require.Contains(t, schema.Properties, field, "runtime response field must be documented")
				require.Contains(t, schema.Required, field, "always-returned fields must be required")
			}
		})
	}
	for _, path := range []string{"/stats/refresh", "/stats/cleanup"} {
		t.Run(path, func(t *testing.T) {
			require.Contains(t, contract.Paths[path], "post", "maintenance operation must be documented")
		})
	}
	cleanup := contract.Components.Schemas["api.CleanupResponse"]
	require.Contains(t, cleanup.Properties, "error")
	require.NotContains(t, cleanup.Required, "error", "successful cleanup omits the error")

	var cleanupOperation struct {
		Responses map[string]struct {
			Content map[string]struct {
				Schema struct {
					Type       string               `yaml:"type"`
					Properties map[string]yaml.Node `yaml:"properties"`
					Required   []string             `yaml:"required"`
				} `yaml:"schema"`
			} `yaml:"content"`
		} `yaml:"responses"`
	}
	operation := contract.Paths["/stats/cleanup"]["post"]
	require.NoError(t, operation.Decode(&cleanupOperation))
	for _, query := range []string{"months=0", "months=1&months=2"} {
		t.Run(query, func(t *testing.T) {
			response := httptest.NewRecorder()
			handleCleanupHistory(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost,
				"/api/stats/cleanup?"+query, nil))
			require.Equal(t, http.StatusBadRequest, response.Code)
			content := cleanupOperation.Responses["400"].Content
			mediaType := response.Header().Get("Content-Type")
			require.Contains(t, content, mediaType, "document the handler's actual error media type")
			schema := content[mediaType].Schema
			require.Equal(t, "object", schema.Type)
			var body map[string]string
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			require.NotEmpty(t, body["error"])
			for field := range body {
				require.Contains(t, schema.Properties, field)
				require.Contains(t, schema.Required, field)
			}
		})
	}
}
