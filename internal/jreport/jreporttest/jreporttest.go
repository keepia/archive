// Package jreporttest builds Exchange Online journal reports for tests, in
// the documented format of a journal report (Microsoft's "Understanding
// Journal Reports"), with synthetic addresses only.
package jreporttest

import (
	"bytes"
	"encoding/base64"
	"strings"
)

// Original is a message with 8-bit text, as Exchange attaches it.
const Original = "From: Alice <alice@example.com>\r\nTo: bob@example.com\r\nSubject: Quartalszahlen\r\n" +
	"Message-ID: <q3@example.com>\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n" +
	"Content-Transfer-Encoding: 8bit\r\n\r\nGrüße aus Köln.\r\n"

// Fields is the field part of a report for Original.
const Fields = "Sender: alice@example.com\r\nSubject: Quartalszahlen\r\nMessage-Id: <q3@example.com>\r\n" +
	"To: bob@example.com\r\n" +
	"To: sales@example.com, Expanded: carol@example.com\r\n" +
	"Cc: Dave <dave@example.com>, Forwarded: erin@example.org\r\n" +
	"Bcc: frank@example.com\r\n" +
	"Recipient: grace@example.net\r\n" +
	"To: BOB@example.com\r\n" + // once, case ignored
	"On-Behalf-Of: heidi@example.com\r\n"

// FieldRecipients is the envelope Fields gives.
var FieldRecipients = []string{"bob@example.com", "sales@example.com", "carol@example.com", "dave@example.com",
	"erin@example.org", "frank@example.com", "grace@example.net"}

// Build returns a journal report with the field part and the original
// attached with the transfer encoding cte ("" for 8bit, "base64",
// "quoted-printable"); closing false leaves out the closing boundary.
func Build(fields, original, cte string, closing bool) []byte {
	return BuildTo("archive@archive.test", fields, original, cte, closing)
}

// BuildTo is Build with the report's To: header.
func BuildTo(to, fields, original, cte string, closing bool) []byte {
	var b bytes.Buffer
	b.WriteString("From: Microsoft Exchange Online <postmaster@tenant.example>\r\nTo: " + to + "\r\n" +
		"Subject: Quartalszahlen\r\nX-MS-Journal-Report:\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"jr-boundary\"\r\n\r\n" +
		"This is a multi-part message in MIME format.\r\n" +
		"--jr-boundary\r\nContent-Type: text/plain; charset=us-ascii\r\n\r\n")
	b.WriteString(fields)
	b.WriteString("\r\n--jr-boundary\r\nContent-Type: message/rfc822\r\n")
	switch cte {
	case "base64":
		b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
		enc := base64.StdEncoding.EncodeToString([]byte(original))
		for len(enc) > 76 {
			b.WriteString(enc[:76] + "\r\n")
			enc = enc[76:]
		}
		b.WriteString(enc)
	case "quoted-printable":
		b.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
		b.WriteString(strings.ReplaceAll(original, "ü", "=C3=BC"))
	default:
		b.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
		b.WriteString(original)
	}
	if closing {
		b.WriteString("\r\n--jr-boundary--\r\n")
	} else {
		b.WriteString("\r\n") // SMTP data ends with a line break
	}
	return b.Bytes()
}

// Bounce wraps a journal report in the non-delivery report Exchange Online
// sends to the alternate journaling mailbox: a multipart/report with a
// text part, a message/delivery-status part with an Original-Recipient and
// a Final-Recipient per recipient (none for recipients nil), and the
// report attached as message/rfc822.
func Bounce(recipients []string, report []byte) []byte {
	var b bytes.Buffer
	b.WriteString("From: Microsoft Outlook <postmaster@tenant.example>\r\nTo: journal-ndr@tenant.example\r\n" +
		"Subject: Undeliverable: Quartalszahlen\r\nDate: Wed, 2 Dec 2026 10:00:00 +0000\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/report; report-type=delivery-status; boundary=\"ndr-boundary\"\r\n\r\n" +
		"--ndr-boundary\r\nContent-Type: multipart/alternative; boundary=\"alt-boundary\"\r\n\r\n" +
		"--alt-boundary\r\nContent-Type: text/plain; charset=us-ascii\r\n\r\nDelivery has failed.\r\n" +
		"--alt-boundary--\r\n\r\n")
	if recipients != nil {
		b.WriteString("--ndr-boundary\r\nContent-Type: message/delivery-status\r\n\r\n" +
			"Reporting-MTA: dns;tenant.example\r\nArrival-Date: Wed, 2 Dec 2026 09:00:00 +0000\r\n")
		for _, r := range recipients {
			b.WriteString("\r\nOriginal-Recipient: rfc822;" + r + "\r\nFinal-Recipient: rfc822;\r\n " + r +
				"\r\nAction: failed\r\nStatus: 5.1.1\r\n")
		}
		b.WriteString("\r\n")
	}
	b.WriteString("--ndr-boundary\r\nContent-Type: message/rfc822\r\n\r\n")
	b.Write(report)
	b.WriteString("\r\n--ndr-boundary--\r\n")
	return b.Bytes()
}
