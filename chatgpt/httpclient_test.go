/*
 * Copyright (C) 2026 Simone Pezzano
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as
 * published by the Free Software Foundation, either version 3 of the
 * License, or (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 */

package chatgpt

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHttpClientAuthModes(t *testing.T) {
	tests := []struct {
		name          string
		authMode      string
		authorization string
		apiKeyHeader  string
	}{
		{name: "default", authMode: "", authorization: "Bearer k", apiKeyHeader: ""},
		{name: "openai", authMode: AuthModeOpenAI, authorization: "Bearer k", apiKeyHeader: ""},
		{name: "azure", authMode: AuthModeAzure, authorization: "", apiKeyHeader: "k"},
		{name: "azure mixed case", authMode: "Azure", authorization: "", apiKeyHeader: "k"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotAuth := ""
			gotApiKey := ""
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				gotApiKey = r.Header.Get("api-key")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()

			client := NewHttpClient(srv.URL, "k", tt.authMode)
			if _, err := client.PostResponses(context.Background(), map[string]any{}); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotAuth != tt.authorization {
				t.Errorf("Authorization = %q, want %q", gotAuth, tt.authorization)
			}
			if gotApiKey != tt.apiKeyHeader {
				t.Errorf("api-key = %q, want %q", gotApiKey, tt.apiKeyHeader)
			}
		})
	}
}
