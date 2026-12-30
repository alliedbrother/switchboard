#!/usr/bin/env python3
"""Deliver the test fixture mails to the demo GreenMail server over SMTP."""
import glob, smtplib, sys, time
from email.message import EmailMessage

# usage: seed_mail.py [smtp-host] [smtp-port]
host, port = (sys.argv[1] if len(sys.argv) > 1 else "127.0.0.1"), int(sys.argv[2] if len(sys.argv) > 2 else 3025)


def send(raw):
    # local_hostname is given because smtplib otherwise reverse-resolves this machine's name, which can hang
    # for minutes on a network with a slow resolver.
    # Docker accepts the TCP connection before GreenMail has started, so retry.
    for attempt in range(30):
        try:
            with smtplib.SMTP(host, port, timeout=10, local_hostname="localhost") as s:
                s.sendmail("sender@example.net", ["sai@example.org"], raw)
            return
        except (smtplib.SMTPException, OSError):
            time.sleep(1)
    raise SystemExit("GreenMail did not accept mail")


for path in sorted(glob.glob("hub/internal/mailsim/testdata/*.eml")):
    send(open(path, "rb").read())

# A mail whose attachment is far over the hub's whole-message limit, and an ordinary one after it: the hub
# must index the first from its text part without transferring the attachment, and still sync the second.
big = EmailMessage()
big["From"], big["To"], big["Subject"] = "Big Sender <big@example.net>", "sai@example.org", "Photos from the harbour"
big["Message-ID"], big["Date"] = "<harbour-photos@example.net>", "Mon, 14 Dec 2026 09:00:00 +0000"
big.set_content("The pelican posed on the harbour wall.")
big.add_attachment(b"ATTACHMENTBYTES" * 100000, maintype="application", subtype="octet-stream", filename="harbour.bin")
send(big.as_bytes())
after = EmailMessage()
after["From"], after["To"], after["Subject"] = "Next Sender <next@example.net>", "sai@example.org", "After the photos"
after["Message-ID"], after["Date"] = "<after-photos@example.net>", "Mon, 14 Dec 2026 10:00:00 +0000"
after.set_content("A heron stood nearby.")
send(after.as_bytes())
print("seeded")
