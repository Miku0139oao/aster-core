package updater

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDownloadForBytesRejectsNonSuccessStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "<html>not found</html>", http.StatusNotFound)
	}))
	defer server.Close()

	_, err := downloadForBytes(server.URL, maxUIDownloadSize)
	if err == nil || !strings.Contains(err.Error(), "unexpected HTTP status") {
		t.Fatalf("error = %v, want unexpected HTTP status", err)
	}
}

func TestDownloadForBytesReturnsBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("payload"))
	}))
	defer server.Close()

	data, err := downloadForBytes(server.URL, maxUIDownloadSize)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "payload" {
		t.Fatalf("data = %q", data)
	}
}
