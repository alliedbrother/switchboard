#!/usr/bin/env python3
"""Deliver the test fixture mails to the demo GreenMail server over SMTP."""
import glob, smtplib, sys, time

# usage: seed_mail.py [smtp-host] [smtp-port]
host, port = (sys.argv[1] if len(sys.argv) > 1 else "127.0.0.1"), int(sys.argv[2] if len(sys.argv) > 2 else 3025)


def send(raw):
    # Docker accepts the TCP connection before GreenMail has started, so retry.
    for attempt in range(30):
        try:
            with smtplib.SMTP(host, port, timeout=10) as s:
                s.sendmail("sender@example.net", ["sai@example.org"], raw)
            return
        except (smtplib.SMTPException, OSError):
            time.sleep(1)
    raise SystemExit("GreenMail did not accept mail")


for path in sorted(glob.glob("hub/internal/mailsim/testdata/*.eml")):
    send(open(path, "rb").read())
print("seeded")
