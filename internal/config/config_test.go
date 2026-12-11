package config

import "testing"

func TestPort(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		def     int
		want    int
		wantErr bool
	}{
		{name: "unset uses default", env: "", def: DefaultControlPlanePort, want: DefaultControlPlanePort},
		{name: "valid override", env: "9090", def: 8080, want: 9090},
		{name: "lowest valid port", env: "1", def: 8080, want: 1},
		{name: "highest valid port", env: "65535", def: 8080, want: 65535},
		{name: "zero is invalid", env: "0", def: 8080, wantErr: true},
		{name: "too high is invalid", env: "65536", def: 8080, wantErr: true},
		{name: "non-numeric is invalid", env: "http", def: 8080, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PORT", tt.env)
			got, err := Port(tt.def)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Port(%d) with PORT=%q: want error, got %d", tt.def, tt.env, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Port(%d) with PORT=%q: unexpected error: %v", tt.def, tt.env, err)
			}
			if got != tt.want {
				t.Fatalf("Port(%d) with PORT=%q = %d, want %d", tt.def, tt.env, got, tt.want)
			}
		})
	}
}
