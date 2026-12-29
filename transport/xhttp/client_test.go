package xhttp

import (
	"sync/atomic"
	"testing"

	"github.com/metacubex/http"
	"github.com/stretchr/testify/require"
)

func TestNewClientCreatesDownloadManagerWithoutUploadReuse(t *testing.T) {
	var uploadCreated, downloadCreated atomic.Int64
	makeUpload := func() http.RoundTripper {
		uploadCreated.Add(1)
		return &testRoundTripper{id: uploadCreated.Load()}
	}
	makeDownload := func() http.RoundTripper {
		downloadCreated.Add(1)
		return &testRoundTripper{id: downloadCreated.Load()}
	}
	cfg := &Config{
		Host: "example.com",
		Path: "/xhttp",
		Mode: "stream-up",
		DownloadConfig: &Config{
			Host: "download.example.com",
			Path: "/xhttp",
			ReuseConfig: &ReuseConfig{
				MaxConcurrency:   "1",
				MaxConnections:   "1",
				HMaxRequestTimes: "10",
			},
		},
	}
	client, err := NewClient(cfg, makeUpload, makeDownload, false)
	require.NoError(t, err)
	defer client.Close()
	require.Nil(t, client.uploadManager)
	require.NotNil(t, client.downloadManager)

	_, down1, err := client.getTransport()
	require.NoError(t, err)
	rt1, ok := down1.(*ReuseTransport)
	require.True(t, ok)
	require.NoError(t, rt1.Close())

	_, down2, err := client.getTransport()
	require.NoError(t, err)
	rt2, ok := down2.(*ReuseTransport)
	require.True(t, ok)
	require.NoError(t, rt2.Close())

	require.Same(t, rt1.entry, rt2.entry)
	require.EqualValues(t, 2, uploadCreated.Load())
	require.EqualValues(t, 1, downloadCreated.Load())
}

func TestNewClientDoesNotBindNilDownloadManager(t *testing.T) {
	var uploadCreated, downloadCreated atomic.Int64
	makeUpload := func() http.RoundTripper {
		uploadCreated.Add(1)
		return &testRoundTripper{id: uploadCreated.Load()}
	}
	makeDownload := func() http.RoundTripper {
		downloadCreated.Add(1)
		return &testRoundTripper{id: downloadCreated.Load()}
	}
	cfg := &Config{
		Host: "example.com",
		Path: "/xhttp",
		Mode: "stream-up",
		ReuseConfig: &ReuseConfig{
			MaxConnections:   "1",
			HMaxRequestTimes: "10",
		},
		DownloadConfig: &Config{
			Host: "download.example.com",
			Path: "/xhttp",
		},
	}
	client, err := NewClient(cfg, makeUpload, makeDownload, false)
	require.NoError(t, err)
	defer client.Close()
	require.NotNil(t, client.uploadManager)
	require.Nil(t, client.downloadManager)

	_, downloadTransport, err := client.getTransport()
	require.NoError(t, err)
	require.IsType(t, &testRoundTripper{}, downloadTransport)
	require.EqualValues(t, 1, downloadCreated.Load())
}

func TestNewClientRequiresDownloadTransportMakerForDownloadReuse(t *testing.T) {
	cfg := &Config{
		Host: "example.com",
		Path: "/xhttp",
		Mode: "stream-up",
		DownloadConfig: &Config{
			Host: "download.example.com",
			Path: "/xhttp",
			ReuseConfig: &ReuseConfig{
				MaxConnections: "1",
			},
		},
	}
	_, err := NewClient(cfg, func() http.RoundTripper { return &testRoundTripper{} }, nil, false)
	require.Error(t, err)
}
