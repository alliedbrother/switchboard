#!/usr/bin/env python3
"""Print the state of a test mailbox: one line per message with its UID and flags, then the count.
Opened read-only, so looking never changes what it looks at."""
import imaplib, re, sys

host, port = sys.argv[1], int(sys.argv[2])
c = imaplib.IMAP4(host, port)
c.login("sai", "app-password-for-tests")
typ, data = c.select("INBOX", readonly=True)
count = int(data[0])
typ, rows = c.fetch("1:*", "(UID FLAGS)") if count else ("OK", [])
for r in rows:
    m = re.search(rb"UID (\d+) FLAGS \(([^)]*)\)|FLAGS \(([^)]*)\).*UID (\d+)", r)
    uid, flags = (m.group(1), m.group(2)) if m.group(1) else (m.group(4), m.group(3))
    print(int(uid), sorted(flags.decode().split()))
print("count", count)
c.logout()
