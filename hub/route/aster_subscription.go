package route

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"

	"github.com/Miku0139oao/aster-core/common/convert"
	"github.com/Miku0139oao/aster-core/common/yaml"
	asterManager "github.com/Miku0139oao/aster-core/component/aster"
	"github.com/Miku0139oao/aster-core/log"

	"github.com/metacubex/chi"
	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
)

// asterSubscriptionUserAgent replaces the user agent the link converter picks at
// random for WebSocket nodes. Otherwise the content of an unchanged subscription
// would differ between requests, and so would its length between HEAD and GET.
const asterSubscriptionUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// asterSubscriptionFormat turns a share link into a subscription document.
type asterSubscriptionFormat struct {
	contentType string
	encode      func(link string) ([]byte, error)
}

// asterSubscriptionFormats is keyed by the format query parameter. The empty key
// is the document served without the parameter.
var asterSubscriptionFormats = map[string]asterSubscriptionFormat{
	"":      {contentType: "text/plain; charset=utf-8", encode: encodeAsterLinkSubscription},
	"clash": {contentType: "text/yaml; charset=utf-8", encode: encodeAsterClashSubscription},
}

func encodeAsterLinkSubscription(link string) ([]byte, error) {
	return []byte(base64.StdEncoding.EncodeToString([]byte(link))), nil
}

func encodeAsterClashSubscription(link string) ([]byte, error) {
	proxies, err := convert.ConvertsV2Ray([]byte(link))
	if err != nil {
		return nil, err
	}
	for _, proxy := range proxies {
		wsOpts, _ := proxy["ws-opts"].(map[string]any)
		if headers, ok := wsOpts["headers"].(map[string]any); ok {
			headers["User-Agent"] = asterSubscriptionUserAgent
		}
	}
	return yaml.Marshal(map[string]any{"proxies": proxies})
}

// asterRotateView is the response to a subscription rotation. SubscriptionURL is
// always present and empty when there is no address.
type asterRotateView struct {
	Revision                   int64                                      `json:"revision"`
	SubscriptionURL            string                                     `json:"subscription_url"`
	SubscriptionURLUnavailable asterManager.SubscriptionUnavailableReason `json:"subscription_url_unavailable,omitempty"`
}

// asterSubscriptionStatus returns the subscription address of a user or the
// reason why there is none. Both are empty when the lookup fails, because it only
// adds to a response about a request that has already succeeded.
func asterSubscriptionStatus(userID string) asterManager.SubscriptionStatus {
	status, err := asterManager.Default.SubscriptionStatus(userID)
	if err != nil {
		log.Warnln("Look up Aster subscription of user %s failed: %s", userID, err)
	}
	return status
}

func rotateAsterSubscription(writer http.ResponseWriter, request *http.Request) {
	input, ok := decodeOptionalAsterUserInput(writer, request)
	if !ok {
		return
	}
	userID := chi.URLParam(request, "id")
	var revision int64
	err := mutateAsterListener(input.Revision, func() (int64, error) {
		return currentAsterUserRevision(userID)
	}, func(expected int64) (err error) {
		_, revision, err = asterManager.Default.RotateSubscription(userID, expected)
		return err
	})
	if err != nil {
		writeAsterManagerError(writer, request, err)
		return
	}
	// The old token is already invalid, so a missing address is not an error.
	status := asterSubscriptionStatus(userID)
	render.JSON(writer, request, asterRotateView{
		Revision: revision, SubscriptionURL: status.URL, SubscriptionURLUnavailable: status.Unavailable,
	})
}

func getAsterSubscription(writer http.ResponseWriter, request *http.Request) {
	header := writer.Header()
	header.Set("Cache-Control", "no-store")
	// The format is checked before the token, so that the answer does not reveal
	// whether the token is valid.
	formatName := request.URL.Query().Get("format")
	format, known := asterSubscriptionFormats[formatName]
	if !known {
		http.Error(writer, "unknown subscription format", http.StatusBadRequest)
		return
	}
	subscription, err := asterManager.Default.Subscription(chi.URLParam(request, "token"))
	if err != nil {
		if !errors.Is(err, asterManager.ErrNotFound) {
			log.Warnln("Build Aster subscription failed: %s", err)
		}
		http.NotFound(writer, request)
		return
	}
	body, err := format.encode(subscription.Link)
	if err != nil {
		log.Warnln("Encode Aster subscription as %q failed: %s", formatName, err)
		http.NotFound(writer, request)
		return
	}
	// Some clients show a total or an expiry of zero as an exhausted quota, so
	// neither is sent.
	header.Set("Subscription-Userinfo", fmt.Sprintf("upload=%d; download=%d", subscription.UploadBytes, subscription.DownloadBytes))
	header.Set("Profile-Title", "base64:"+base64.StdEncoding.EncodeToString([]byte(subscription.Name)))
	header.Set("Content-Type", format.contentType)
	header.Set("Content-Length", strconv.Itoa(len(body)))
	if request.Method == http.MethodGet {
		_, _ = writer.Write(body)
	}
}
