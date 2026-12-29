package hubapp

import (
	"fmt"
	"net"
	"net/url"

	"github.com/switchboard-app/switchboard/hub/internal/config"

	qrcode "github.com/skip2/go-qrcode"
)

// PairingLink is the address a device opens or scans to pair: the hub's address and a one-time code.
func PairingLink(hubURL, code string) string {
	return "switchboard://pair?hub=" + url.QueryEscape(hubURL) + "&code=" + code
}

// PairingQR draws the link as a QR code.
func PairingQR(link string) (*qrcode.QRCode, error) { return qrcode.New(link, qrcode.Medium) }

// PairingURL is the address a device should use to reach this hub. An explicit public_url wins; otherwise
// it follows the transport the hub actually serves, and only for a loopback listener, where the address is
// known. A wildcard or non-loopback listener may sit behind a proxy or another name, so it must be told.
func PairingURL(cfg *config.Config) (string, error) {
	if cfg.PublicURL != "" {
		return cfg.PublicURL, nil
	}
	host, _, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return "", fmt.Errorf("listen address %q: %w", cfg.Listen, err)
	}
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return "", fmt.Errorf("the hub listens on %q, which devices may reach by another name; set public_url to the address they should use", cfg.Listen)
	}
	if cfg.TLSCert != "" {
		return "https://" + cfg.Listen, nil
	}
	return "http://" + cfg.Listen, nil
}
