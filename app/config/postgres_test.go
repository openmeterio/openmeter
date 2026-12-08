package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPostgresConnectionParamsAsURLHost(t *testing.T) {
	tests := []struct {
		name string
		host string
		port uint16
		want string
	}{
		{name: "hostname", host: "localhost", port: 5432, want: "localhost:5432"},
		{name: "IPv4", host: "127.0.0.1", port: 5432, want: "127.0.0.1:5432"},
		{name: "IPv6", host: "::1", port: 5432, want: "[::1]:5432"},
		{name: "IPv6 without port", host: "::1", want: "[::1]"},
		{name: "bracketed IPv6", host: "[::1]", port: 5432, want: "[::1]:5432"},
		{name: "port in host", host: "localhost:5432", want: "localhost:5432"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := PostgresConnectionParams{
				Host:     tt.host,
				Port:     tt.port,
				Database: "openmeter",
				User:     "user",
				Password: "pass",
			}

			assert.Equal(t, "postgresql://user:pass@"+tt.want+"/openmeter", params.AsURL())
		})
	}
}
