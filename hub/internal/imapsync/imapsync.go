// Package imapsync copies mail from an IMAP account into the store.
//
// The sync is read-only by construction: folders are opened with EXAMINE
// (read-only select) and bodies are fetched with BODY.PEEK, so the server
// never sees a flag change, move or delete from Switchboard.
package imapsync

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"

	"github.com/switchboard-app/switchboard/hub/internal/store"
)

type Account struct {
	Name     string // label shown in the inbox
	Addr     string // host:port
	Security string // "tls", "starttls" or "none" (local test servers only)
	User     string
	Password string
	Folders  []string
}

// maxBody bounds the text kept per message so one huge mail cannot bloat the store.
const maxBody = 256 << 10

func dial(a Account) (*imapclient.Client, error) {
	opts := &imapclient.Options{TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	switch a.Security {
	case "tls", "":
		return imapclient.DialTLS(a.Addr, opts)
	case "starttls":
		return imapclient.DialStartTLS(a.Addr, opts)
	case "none":
		return imapclient.DialInsecure(a.Addr, opts)
	}
	return nil, fmt.Errorf("unknown security %q", a.Security)
}

// Sync fetches messages newer than the stored position for each folder and
// reports how many were added. A failing folder stops the sync with its error;
// folders already stored stay.
func Sync(ctx context.Context, a Account, st *store.Store) (int, error) {
	c, err := dial(a)
	if err != nil {
		return 0, fmt.Errorf("connect %s: %w", a.Addr, err)
	}
	defer c.Close()
	if err := c.Login(a.User, a.Password).Wait(); err != nil {
		return 0, fmt.Errorf("login: %w", err)
	}
	defer func() { c.Logout().Wait() }()
	folders := a.Folders
	if len(folders) == 0 {
		folders = []string{"INBOX"}
	}
	total := 0
	for _, f := range folders {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, err := syncFolder(c, a, f, st)
		total += n
		if err != nil {
			return total, fmt.Errorf("folder %s: %w", f, err)
		}
	}
	return total, nil
}

func syncFolder(c *imapclient.Client, a Account, folder string, st *store.Store) (int, error) {
	sel, err := c.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return 0, err
	}
	validity, last, err := st.SyncPosition(a.Name, folder)
	if err != nil {
		return 0, err
	}
	if validity != 0 && validity != sel.UIDValidity {
		if err := st.ResetFolder(a.Name, folder); err != nil {
			return 0, err
		}
		last = 0
	}
	if sel.NumMessages == 0 {
		return 0, st.SetSyncPosition(a.Name, folder, sel.UIDValidity, last)
	}
	var set imap.UIDSet
	set.AddRange(imap.UID(last+1), 0) // last+1:*
	section := &imap.FetchItemBodySection{Peek: true}
	cmd := c.Fetch(set, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}})
	bufs, err := cmd.Collect()
	if err != nil {
		return 0, err
	}
	added := 0
	maxUID := last
	// "N:*" always returns the newest message even when it is older than N.
	for _, b := range sortByUID(bufs) {
		if uint32(b.UID) <= last {
			continue
		}
		m, err := parse(a.Name, folder, sel.UIDValidity, uint32(b.UID), b.FindBodySection(section), st)
		if err != nil {
			// A message that cannot be parsed is skipped, not fatal for the inbox.
			maxUID = max(maxUID, uint32(b.UID))
			continue
		}
		ok, err := st.AddMessage(m)
		if err != nil {
			return added, err
		}
		if ok {
			added++
		}
		maxUID = max(maxUID, uint32(b.UID))
	}
	return added, st.SetSyncPosition(a.Name, folder, sel.UIDValidity, maxUID)
}

func sortByUID(b []*imapclient.FetchMessageBuffer) []*imapclient.FetchMessageBuffer {
	out := append([]*imapclient.FetchMessageBuffer(nil), b...)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].UID < out[j-1].UID; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func init() { message.CharsetReader = charset.Reader }

var tagRE = regexp.MustCompile(`(?s)<(script|style)[^>]*>.*?</(script|style)>|<[^>]+>`)

func parse(account, folder string, validity, uid uint32, raw []byte, st *store.Store) (store.Message, error) {
	if raw == nil {
		return store.Message{}, errors.New("no body")
	}
	mr, err := mail.CreateReader(strings.NewReader(string(raw)))
	if mr == nil {
		return store.Message{}, err
	}
	h := mr.Header
	m := store.Message{Account: account, Folder: folder, UIDValidity: validity, UID: uid}
	m.Subject, _ = h.Subject()
	m.MessageID = strings.Trim(strings.TrimSpace(h.Get("Message-Id")), "<>")
	if d, err := h.Date(); err == nil {
		m.SentAt = d
	} else {
		m.SentAt = time.Unix(0, 0)
	}
	if from, err := h.AddressList("From"); err == nil && len(from) > 0 {
		m.FromName, m.FromAddr = from[0].Name, from[0].Address
	}
	var plain, htmlBody string
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		if ih, ok := p.Header.(*mail.InlineHeader); ok {
			ct, _, _ := ih.ContentType()
			b, _ := io.ReadAll(io.LimitReader(p.Body, maxBody))
			switch ct {
			case "text/plain":
				if plain == "" {
					plain = string(b)
				}
			case "text/html":
				if htmlBody == "" {
					htmlBody = string(b)
				}
			}
		}
	}
	m.Body = plain
	if m.Body == "" && htmlBody != "" {
		m.Body = strings.TrimSpace(html.UnescapeString(tagRE.ReplaceAllString(htmlBody, " ")))
	}
	m.Body = strings.TrimSpace(strings.ToValidUTF8(m.Body, ""))
	m.Subject = strings.ToValidUTF8(m.Subject, "")

	m.ThreadKey, err = threadKey(account, h, m, st)
	return m, err
}

func ids(v string) []string {
	var out []string
	for _, f := range strings.Fields(v) {
		if id := strings.Trim(f, "<>"); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// threadKey joins a reply to its thread through References or In-Reply-To
// and otherwise starts a thread keyed by the message's own id. The first
// reference is the thread root, so a reply that arrives before its parent
// still lands in the parent's thread once the parent syncs.
func threadKey(account string, h mail.Header, m store.Message, st *store.Store) (string, error) {
	refs := append(ids(h.Get("References")), ids(h.Get("In-Reply-To"))...)
	for _, r := range refs {
		k, err := st.ThreadKeyFor(account, r)
		if err != nil {
			return "", err
		}
		if k != "" {
			return k, nil
		}
	}
	if len(refs) > 0 {
		return refs[0], nil
	}
	if m.MessageID != "" {
		return m.MessageID, nil
	}
	return fmt.Sprintf("uid:%s:%d:%d", m.Folder, m.UIDValidity, m.UID), nil
}
