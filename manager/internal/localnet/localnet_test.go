package localnet

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExplicitLocalRouting(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"opc.tcp://192.0.2.46:4841/", "opc.tcp://127.0.0.1:4841/"},
		{"opc.tcp://192.0.2.46:4842", "opc.tcp://127.0.0.1:4842"},
		{"opc.tcp://192.0.2.58:4841", "opc.tcp://192.0.2.58:4841"},
		{"http://192.0.2.46.example:8090", "http://192.0.2.46.example:8090"},
		{"opc.tcp://127.0.0.1:4841", "opc.tcp://127.0.0.1:4841"},
	} {
		if got := Endpoint(tc.in, "192.0.2.46"); got != tc.want {
			t.Errorf("%s => %s, want %s", tc.in, got, tc.want)
		}
		if got := Endpoint(tc.in, ""); got != tc.in {
			t.Fatal("disabled mapping changed endpoint")
		}
	}
}

func TestHTTPWithoutAssignedPublicIPPreservesIdentity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Host) }))
	defer server.Close()
	endpoint := strings.Replace(server.URL, "127.0.0.1", "192.0.2.46", 1)
	transport := Transport("192.0.2.46")
	defer transport.CloseIdleConnections()
	client := http.Client{Transport: transport}
	response, err := client.Get(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || string(body) != strings.TrimPrefix(endpoint, "http://") {
		t.Fatalf("Host changed: %s, %v", body, err)
	}
}

func TestLocalHostValidation(t *testing.T) {
	for _, host := range []string{"0.0.0.0", "::", "224.0.0.1", "255.255.255.255", "localhost", "192.0.2.46:4841"} {
		if Validate(host) == nil {
			t.Errorf("accepted invalid local host %q", host)
		}
	}
	for _, host := range []string{"", "192.0.2.46", "2001:db8::46"} {
		if err := Validate(host); err != nil {
			t.Fatal(err)
		}
	}
}
