package hubapp

import (
	"net/url"

	qrcode "github.com/skip2/go-qrcode"
)

// PairingLink is the address a device opens or scans to pair: the hub's address and a one-time code.
func PairingLink(hubURL, code string) string {
	return "switchboard://pair?hub=" + url.QueryEscape(hubURL) + "&code=" + code
}

// PairingQR draws the link as a QR code.
func PairingQR(link string) (*qrcode.QRCode, error) { return qrcode.New(link, qrcode.Medium) }
