// Package imapsync copies mail from an IMAP account into the store.
//
// The sync is read-only by construction: folders are opened with EXAMINE
// (read-only select) and bodies are fetched with BODY.PEEK, so the server
// never sees a flag change, move or delete from Switchboard.
package imapsync

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"

	"github.com/switchboard-app/switchboard/hub/internal/connector"
	"github.com/switchboard-app/switchboard/hub/internal/store"
)

type Account struct {
	ID       string // stable identity from server and login; keys all stored mail
	Name     string // label shown in the inbox
	Addr     string // host:port
	Security string // "tls", "starttls" or "none" (loopback test servers only)
	User     string
	Password string
	Folders  []string
}

// maxBody bounds the text kept per message; maxRaw bounds what is fetched, so
// attachments cannot exhaust memory; batchSize bounds messages in flight.
const (
	maxBody = 256 << 10
	maxRaw  = 1 << 20
	// maxMeta bounds what the server may send for one large message's structure, header fields or envelope.
	// A field list limits which fields come back, not how long each is, so the bound is on the bytes read.
	maxMeta = 256 << 10
)

// batchSize and afterBatch are variables so a test can stop a sync between two batches, which is the only
// way to leave a rebuild partly staged.
var (
	batchSize     = 25
	afterBatch    = func() {}
	betweenPasses = func() {} // runs after an oversized message ends a pass, before the next connection
)

// Connector reads one IMAP account and never writes to it.
type Connector struct{ Acct Account }

func (Connector) Kind() string { return "imap" }
func (Connector) Capabilities() connector.Capabilities {
	return connector.Capabilities{ReadOnly: true}
}
func (c Connector) Sync(ctx context.Context, st *store.Store) (int, error) {
	return Sync(ctx, c.Acct, st)
}

// dial opens the connection under ctx: ending ctx closes the socket, so a server that accepts and then
// stays silent cannot hold a sync (and the lock around it) for the library's own connect timeout.
func dial(ctx context.Context, a Account) (*imapclient.Client, *budgetConn, func(), error) {
	var d net.Dialer
	raw, err := d.DialContext(ctx, "tcp", a.Addr)
	if err != nil {
		return nil, nil, nil, err
	}
	conn := &budgetConn{Conn: raw}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	opts := &imapclient.Options{TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	var c *imapclient.Client
	switch a.Security {
	case "tls", "":
		opts.TLSConfig.ServerName = hostOf(a.Addr)
		tc := tls.Client(conn, opts.TLSConfig)
		if err = tc.HandshakeContext(ctx); err == nil {
			c = imapclient.New(tc, opts)
		}
	case "starttls":
		c, err = imapclient.NewStartTLS(conn, opts)
	case "none":
		c = imapclient.New(conn, opts)
	default:
		err = fmt.Errorf("unknown security %q", a.Security)
	}
	if err != nil {
		stop()
		conn.Close()
		return nil, nil, nil, err
	}
	return c, conn, func() { stop() }, nil
}

// budgetConn counts what the server sends while a limit is armed and, once it is passed, closes the
// connection: the only way to stop a server that streams an oversized header, since the client library
// reads a literal whole.
//
// The client's reader goroutine calls Read while the sync goroutine arms and disarms, so the fields are atomic.
type budgetConn struct {
	net.Conn
	limit, read atomic.Int64
	tripped     atomic.Bool
}

func (b *budgetConn) arm(limit int64) { b.read.Store(0); b.limit.Store(limit) }
func (b *budgetConn) disarm()         { b.limit.Store(0) }

func (b *budgetConn) Read(p []byte) (int, error) {
	n, err := b.Conn.Read(p)
	if limit := b.limit.Load(); limit > 0 && b.read.Add(int64(n)) > limit {
		b.tripped.Store(true)
		b.Conn.Close()
		return 0, errMetaTooLarge
	}
	return n, err
}

var errMetaTooLarge = errors.New("message metadata exceeds the size limit")

// oversizedError reports a message whose metadata passed maxMeta. Sync skips it on a fresh connection.
type oversizedError struct{ skipKey }

// skipKey names a message by folder, UID validity and UID: a UID means another message once the folder is
// renumbered, so a skip never carries over a validity change.
type skipKey struct {
	Folder        string
	Validity, UID uint32
}

func (e *oversizedError) Error() string {
	return fmt.Sprintf("folder %s uid %d: %v", e.Folder, e.UID, errMetaTooLarge)
}

// SkippedError is returned after a sync that finished everything else but could not read some messages
// because their metadata was too large. Each one is stored as a visible placeholder, so the inbox shows that
// it exists; the error puts the count on the account.
type SkippedError struct{ Count int }

func (e *SkippedError) Error() string {
	return fmt.Sprintf("%d message(s) too large to read were kept as placeholders", e.Count)
}

func hostOf(addr string) string {
	h, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return h
}

// AuthError marks a rejected login, so apps can tell a wrong password from an empty mailbox.
type AuthError struct{ Err error }

func (e *AuthError) Error() string { return "login rejected: " + e.Err.Error() }
func (e *AuthError) Unwrap() error { return e.Err }

// Sync fetches messages newer than the stored position for each folder and
// reports how many were added. A failing folder stops the sync with its error;
// its position stays at the last message that was stored.
func Sync(ctx context.Context, a Account, st *store.Store) (int, error) {
	skip, kept := map[skipKey]bool{}, map[skipKey]bool{}
	total := 0
	for {
		n, err := pass(ctx, a, st, skip, kept)
		total += n
		var big *oversizedError
		if !errors.As(err, &big) {
			if err == nil && len(kept) > 0 {
				err = &SkippedError{Count: len(kept)}
			}
			return total, err
		}
		// The message is skipped and the sync goes on over a new connection, so one oversized message
		// never holds back the mail after it.
		log.Printf("imap %s: skipping %v", a.Name, big)
		skip[big.skipKey] = true
		betweenPasses()
	}
}

func pass(ctx context.Context, a Account, st *store.Store, skip, kept map[skipKey]bool) (int, error) {
	c, bc, detach, err := dial(ctx, a)
	if err != nil {
		return 0, fmt.Errorf("connect %s: %w", a.Addr, err)
	}
	// Cancellation closes the socket while Sync runs; once it returns, the watcher must not outlive it
	// on a context that lives on (a daemon's own).
	defer detach()
	defer c.Close()
	if err := c.Login(a.User, a.Password).Wait(); err != nil {
		return 0, &AuthError{err}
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
		n, err := syncFolder(ctx, c, bc, a, f, st, skip, kept)
		total += n
		if err != nil {
			return total, fmt.Errorf("folder %s: %w", f, err)
		}
	}
	return total, nil
}

func syncFolder(ctx context.Context, c *imapclient.Client, bc *budgetConn, a Account, folder string, st *store.Store, skip, kept map[skipKey]bool) (int, error) {
	sel, err := c.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return 0, err
	}
	validity, last, err := st.SyncPosition(a.ID, folder)
	if err != nil {
		return 0, err
	}
	// When the server renumbered the folder, the replacement is staged beside
	// the old mail and switched in only after it was fetched completely.
	rebuild := validity != 0 && validity != sel.UIDValidity
	if rebuild {
		last = 0
		if err := st.BeginRebuild(a.ID, folder); err != nil {
			return 0, err
		}
		// Placeholders of the old numbering are replaced by the rebuild's own.
		for k := range kept {
			if k.Folder == folder {
				delete(kept, k)
			}
		}
	}
	finish := func(lastUID uint32) error {
		if rebuild {
			return st.CommitRebuild(a.ID, folder, sel.UIDValidity, lastUID)
		}
		return st.SetSyncPosition(a.ID, folder, sel.UIDValidity, lastUID)
	}
	if sel.NumMessages == 0 {
		return 0, finish(last)
	}

	var set imap.UIDSet
	set.AddRange(imap.UID(last+1), 0) // last+1:*
	found, err := c.UIDSearch(&imap.SearchCriteria{UID: []imap.UIDSet{set}}, nil).Wait()
	if err != nil {
		return 0, err
	}
	var uids []imap.UID
	for _, u := range found.AllUIDs() {
		// "N:*" always includes the newest message even when it is older than N.
		if uint32(u) > last {
			uids = append(uids, u)
		}
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })

	added, maxUID := 0, last
	// A failure leaves the position at the last stored message (live folders) so
	// the next sync retries the rest; a rebuild commits nothing until complete.
	fail := func(err error) (int, error) {
		if !rebuild && maxUID > last {
			st.SetSyncPosition(a.ID, folder, sel.UIDValidity, maxUID)
		}
		return added, err
	}
	for len(uids) > 0 {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		n := min(batchSize, len(uids))
		batch := uids[:n]
		uids = uids[n:]
		var wanted []imap.UID
		for _, u := range batch {
			if !skip[skipKey{folder, sel.UIDValidity, uint32(u)}] {
				wanted = append(wanted, u)
			}
		}
		bufs, err := fetchBodies(c, bc, folder, sel.UIDValidity, wanted)
		if err != nil {
			return fail(err)
		}
		got := map[imap.UID]*imapclient.FetchMessageBuffer{}
		for _, b := range bufs {
			got[b.UID] = b
		}
		// Messages and placeholders are filed in UID order, and the cursor moves with each one, so a failure
		// leaves every higher UID for the retry. A lower UID is handled, not necessarily stored: unparsable
		// mail and mail that disappeared from the server are passed over.
		for _, u := range batch {
			if key := (skipKey{folder, sel.UIDValidity, uint32(u)}); skip[key] {
				ph := placeholder(a.ID, folder, sel.UIDValidity, uint32(u), rebuild)
				ok, err := file(st, ph, nil)
				if err != nil {
					return fail(err)
				}
				if ok {
					added++
				}
				kept[key] = true
			} else if b := got[u]; b != nil {
				var raw []byte
				if len(b.BodySection) > 0 {
					raw = b.BodySection[0].Bytes
				}
				m, refs, perr := parse(a.ID, folder, sel.UIDValidity, uint32(b.UID), raw)
				if perr == nil {
					m.Staged = rebuild
					ok, err := file(st, m, refs)
					if err != nil {
						return fail(err)
					}
					if ok {
						added++
					}
				}
				// A message that cannot be parsed is skipped; a storage failure above is not.
			}
			maxUID = max(maxUID, uint32(u))
		}
		afterBatch()
	}
	return added, finish(maxUID)
}

// fetchBodies reads a batch without setting \Seen. Sizes come first: ordinary messages are fetched whole,
// and a message larger than maxRaw is read as its headers plus its first text part, never as a partial
// body (some servers, GreenMail among them, answer a partial fetch in a form the client cannot parse)
// and never with its attachments.
func fetchBodies(c *imapclient.Client, bc *budgetConn, folder string, validity uint32, uids []imap.UID) ([]*imapclient.FetchMessageBuffer, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	var all imap.UIDSet
	for _, u := range uids {
		all.AddNum(u)
	}
	sizes, err := c.Fetch(all, &imap.FetchOptions{UID: true, RFC822Size: true}).Collect()
	if err != nil {
		return nil, err
	}
	var small imap.UIDSet
	var large []imap.UID
	for _, s := range sizes {
		if s.RFC822Size > maxRaw {
			large = append(large, s.UID)
		} else {
			small.AddNum(s.UID)
		}
	}
	var out []*imapclient.FetchMessageBuffer
	if len(large) < len(sizes) {
		got, err := c.Fetch(small, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{{Peek: true}}}).Collect()
		if err != nil {
			return nil, err
		}
		out = append(out, got...)
	}
	for _, u := range large {
		b, err := fetchHead(c, bc, u)
		var refusal *imap.Error
		switch {
		case err == nil:
			out = append(out, b)
		case bc.tripped.Load():
			return nil, &oversizedError{skipKey{folder, validity, uint32(u)}}
		case errors.As(err, &refusal) && refusal.Code == imap.ResponseCodeNonExistent:
			// The server says the message is gone: nothing to read, and the rest of the batch goes on.
			// Any other refusal or a broken connection aborts the sync with the cursor behind the
			// message, so a refusal that later clears is tried again.
			out = append(out, &imapclient.FetchMessageBuffer{UID: u})
		default:
			return nil, err
		}
	}
	return out, nil
}

// envelopeHeader renders the envelope fields the parser reads as a header block.
func envelopeHeader(e *imap.Envelope) []byte {
	var b bytes.Buffer
	line := func(k, v string) {
		v = strings.NewReplacer("\r", " ", "\n", " ").Replace(v)
		if v != "" {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	line("Subject", e.Subject)
	line("Message-Id", e.MessageID)
	if !e.Date.IsZero() {
		line("Date", e.Date.Format(time.RFC1123Z))
	}
	var from []string
	for _, a := range e.From {
		if addr := a.Addr(); addr != "" {
			from = append(from, (&mail.Address{Name: a.Name, Address: addr}).String())
		}
	}
	line("From", strings.Join(from, ", "))
	line("In-Reply-To", strings.Join(e.InReplyTo, " "))
	return b.Bytes()
}

func sectionBytes(b *imapclient.FetchMessageBuffer) []byte {
	if len(b.BodySection) == 0 {
		return nil
	}
	return b.BodySection[0].Bytes
}

var headFields = []string{"Subject", "Message-Id", "Date", "From", "References", "In-Reply-To"}

// fetchHead builds a message from a large one's headers and its first readable text part.
func fetchHead(c *imapclient.Client, bc *budgetConn, uid imap.UID) (*imapclient.FetchMessageBuffer, error) {
	var one imap.UIDSet
	one.AddNum(uid)
	bc.arm(maxMeta)
	defer bc.disarm()
	// Extended structure carries the dispositions that tell an attached file from inline text.
	st, err := c.Fetch(one, &imap.FetchOptions{UID: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}}).Collect()
	if err != nil {
		return nil, fmt.Errorf("uid %d: body structure: %w", uid, err)
	}
	if len(st) == 0 {
		return &imapclient.FetchMessageBuffer{UID: uid}, nil
	}
	// Only the fields the parser reads: a message with a huge header block costs the same as any other.
	hd, err := c.Fetch(one, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{{Specifier: imap.PartSpecifierHeader, HeaderFields: headFields, Peek: true}}}).Collect()
	if err != nil {
		return nil, fmt.Errorf("uid %d: header: %w", uid, err)
	}
	if len(hd) == 0 {
		return &imapclient.FetchMessageBuffer{UID: uid}, nil
	}
	fields := sectionBytes(hd[0])
	if len(fields) == 0 {
		// The client quotes the field names, and GreenMail answers a quoted list with an empty section. These
		// fields always exist, so an empty section means the server cannot honour the list. ENVELOPE is the
		// bounded form every server has: it carries the same fields except References, so threading by
		// In-Reply-To still works and the header size no longer matters.
		env, err := c.Fetch(one, &imap.FetchOptions{UID: true, Envelope: true}).Collect()
		if err != nil {
			return nil, fmt.Errorf("uid %d: envelope: %w", uid, err)
		}
		if len(env) > 0 && env[0].Envelope != nil {
			fields = envelopeHeader(env[0].Envelope)
		}
	}
	// The header reader needs the terminating blank line, which a field-list section may lack.
	if !bytes.HasSuffix(fields, []byte("\r\n\r\n")) {
		fields = append(append([]byte(nil), fields...), "\r\n"...)
	}
	header, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(fields)))
	if err != nil {
		return &imapclient.FetchMessageBuffer{UID: uid}, nil // unreadable headers: skipped as malformed
	}
	bc.disarm() // the text part below is bounded by its declared size
	path, part := firstTextPart(st[0].BodyStructure)
	var text []byte
	if part != nil && part.Size <= maxRaw {
		sec := &imap.FetchItemBodySection{Part: path, Peek: true}
		got, err := c.Fetch(one, &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{sec}}).Collect()
		if err != nil {
			return nil, fmt.Errorf("uid %d: text part: %w", uid, err)
		}
		if len(got) > 0 {
			text = sectionBytes(got[0])
		}
	}
	for _, k := range []string{"Content-Type", "Content-Transfer-Encoding", "Content-Disposition", "Mime-Version"} {
		header.Del(k)
	}
	if part != nil && text != nil {
		ct := part.Type + "/" + part.Subtype
		if cs := part.Params["charset"]; cs != "" {
			ct += "; charset=" + cs
		}
		header.Set("Content-Type", ct)
		if part.Encoding != "" {
			header.Set("Content-Transfer-Encoding", part.Encoding)
		}
	}
	var raw bytes.Buffer
	if err := textproto.WriteHeader(&raw, header); err != nil {
		return nil, err
	}
	raw.Write(text)
	return &imapclient.FetchMessageBuffer{UID: uid, BodySection: []imapclient.FetchBodySectionBuffer{{Bytes: raw.Bytes()}}}, nil
}

// firstTextPart finds the first text/plain part, else the first text/html part, and its section path.
func firstTextPart(bs imap.BodyStructure) ([]int, *imap.BodyStructureSinglePart) {
	var plainPath, htmlPath []int
	var plain, htmlPart *imap.BodyStructureSinglePart
	if bs == nil {
		return nil, nil
	}
	bs.Walk(func(path []int, p imap.BodyStructure) bool {
		sp, ok := p.(*imap.BodyStructureSinglePart)
		if !ok || !strings.EqualFold(sp.Type, "text") {
			return true
		}
		// The normal parser reads only inline text; an attachment that happens to be text is not the body.
		if d := sp.Disposition(); d != nil && strings.EqualFold(d.Value, "attachment") {
			return true
		}
		switch strings.ToLower(sp.Subtype) {
		case "plain":
			if plain == nil {
				plain, plainPath = sp, append([]int(nil), path...)
			}
		case "html":
			if htmlPart == nil {
				htmlPart, htmlPath = sp, append([]int(nil), path...)
			}
		}
		return true
	})
	if plain != nil {
		return plainPath, plain
	}
	return htmlPath, htmlPart
}

// file stores the message under its thread and merges provisional threads of
// replies that arrived before it.
func file(st *store.Store, m store.Message, refs []string) (bool, error) {
	key := ""
	for _, r := range refs {
		k, err := st.ThreadKeyFor(m.Account, r, m.Staged, m.Folder)
		if err != nil {
			return false, err
		}
		if k != "" {
			key = k
			break
		}
	}
	switch {
	case key != "":
	case len(refs) > 0:
		key = refs[0]
	case m.MessageID != "":
		key = m.MessageID
	default:
		key = fmt.Sprintf("uid:%s:%d:%d", m.Folder, m.UIDValidity, m.UID)
	}
	m.ThreadKey = key
	ok, err := st.AddMessage(m)
	if err != nil {
		return false, err
	}
	if m.MessageID != "" {
		// Replies filed under this message's id before it arrived join its thread.
		err = st.JoinThread(m.Account, m.MessageID, key, m.Staged, m.Folder)
	}
	return ok, err
}

func init() { message.CharsetReader = charset.Reader }

var tagRE = regexp.MustCompile(`(?s)<(script|style)[^>]*>.*?</(script|style)>|<[^>]+>`)

// parse reads one message without touching the store; refs are the ids it
// replies to, root first. An error means the message itself is malformed.
func parse(account, folder string, validity, uid uint32, raw []byte) (store.Message, []string, error) {
	if raw == nil {
		return store.Message{}, nil, errors.New("no body")
	}
	mr, err := mail.CreateReader(strings.NewReader(string(raw)))
	if mr == nil {
		return store.Message{}, nil, err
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
	refs := append(ids(h.Get("References")), ids(h.Get("In-Reply-To"))...)
	return m, refs, nil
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

// placeholder stands in for a message whose metadata was too large to read. It has no Message-ID, so the
// store's folder, validity and UID identity keeps one per message, even across folders that share numbers.
func placeholder(account, folder string, validity, uid uint32, staged bool) store.Message {
	return store.Message{Account: account, Folder: folder, UIDValidity: validity, UID: uid, Staged: staged,
		SentAt:  time.Now().UTC(),
		Subject: "Message too large to read",
		Body:    "Switchboard could not read this message: its metadata is larger than the hub's limit. Open it in your mail app."}
}
