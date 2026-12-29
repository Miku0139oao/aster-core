package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	mihomoHttp "github.com/Miku0139oao/aster-core/component/http"

	"github.com/metacubex/http"
)

const defaultHttpTimeout = time.Second * 90

var errDownloadTooLarge = errors.New("download exceeds the size limit")

// downloadForBytes returns the body of a successful response. The limit applies
// to the decoded body, so a small compressed response cannot grow past it.
func downloadForBytes(url string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultHttpTimeout)
	defer cancel()
	resp, err := mihomoHttp.HttpRequest(ctx, url, http.MethodGet, nil, nil)
	if err != nil {
		return nil, mihomoHttp.RedactURLError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("%w of %d bytes", errDownloadTooLarge, limit)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w of %d bytes", errDownloadTooLarge, limit)
	}
	return data, nil
}

func saveFile(bytes []byte, path string) error {
	return os.WriteFile(path, bytes, 0o644)
}
