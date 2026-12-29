package dca

import (
	"net/http"
	"strings"
	"time"

	"github.com/LightningTipBot/LightningTipBot/internal"
	log "github.com/sirupsen/logrus"
)

// NotifyDeposit checks whether the given recipient username matches the configured
// DCA wallet username and, if so, asks the DCA backend to reset its retry counts.
func NotifyDeposit(toUsername string) {
	wallet := strings.TrimPrefix(internal.Configuration.DCA.WalletUsername, "@")
	if wallet == "" || strings.TrimPrefix(toUsername, "@") != wallet {
		return
	}

	apiUrl := strings.TrimSuffix(internal.Configuration.DCA.ApiUrl, "/")
	if apiUrl == "" {
		log.Errorln("[DCA] dca.api_url is not configured, skipping reset-retry-counts call")
		return
	}

	resetRetryCounts(apiUrl, internal.Configuration.DCA.CallbackSecret)
}

// httpClient is shared by all calls, so connections are reused.
var httpClient = &http.Client{Timeout: 10 * time.Second}

func resetRetryCounts(apiUrl, secret string) {
	req, err := http.NewRequest(http.MethodPost, apiUrl+"/transaction/reset-retry-counts", nil)
	if err != nil {
		log.Errorf("[DCA] Error creating reset-retry-counts request: %s", err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		req.Header.Set("X-Callback-Secret", secret)
	} else {
		log.Warnln("[DCA] dca.callback_secret is not set; the DCA backend can't tell this call is from the bot")
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		log.Errorf("[DCA] Error calling reset-retry-counts: %s", err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		log.Errorf("[DCA] reset-retry-counts answered HTTP %d", resp.StatusCode)
		return
	}
	log.Infof("[DCA] reset-retry-counts called (HTTP %d)", resp.StatusCode)
}
