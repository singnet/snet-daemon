package ipfsutils

import (
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/singnet/snet-daemon/v6/config"
	"go.uber.org/zap"
)

var lighthouseHTTPClient = &http.Client{Timeout: 30 * time.Second}

func GetLighthouseFile(cID string) ([]byte, error) {
	zap.L().Debug("Getting lighthouse file", zap.String("cid", cID))
	resp, err := lighthouseHTTPClient.Get(config.GetString(config.LighthouseEndpoint) + cID)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("lighthouse returned status %d", resp.StatusCode)
	}
	file, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return file, nil
}
