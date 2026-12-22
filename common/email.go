package common

import (
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"mime"
	"net/mail"
	"net/smtp"
	"net/url"
	"slices"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"
)

func generateMessageID(sender *mail.Address) string {
	domain := sender.Address[strings.LastIndexByte(sender.Address, '@')+1:]
	return fmt.Sprintf("<%d.%s@%s>", time.Now().UnixNano(), GetRandomString(12), domain)
}

func shouldUseSMTPLoginAuth() bool {
	if SMTPForceAuthLogin {
		return true
	}
	return isOutlookServer(SMTPAccount) || slices.Contains(EmailLoginAuthServerList, SMTPServer)
}

func getSMTPAuth() smtp.Auth {
	return AutoSMTPAuth(SMTPAccount, SMTPToken)
}

func shouldAuthenticateSMTP() bool {
	return SMTPAccount != "" && SMTPToken != ""
}

func smtpTLSConfig() *tls.Config {
	return &tls.Config{
		ServerName:         SMTPServer,
		InsecureSkipVerify: SMTPInsecureSkipVerify, // #nosec G402 -- admin-controlled SMTP compatibility option.
	}
}

func newSMTPClient(addr string) (*smtp.Client, error) {
	if SMTPSSLEnabled || (SMTPPort == 465 && !SMTPStartTLSEnabled) {
		conn, err := tls.Dial("tcp", addr, smtpTLSConfig())
		if err != nil {
			return nil, err
		}
		client, err := smtp.NewClient(conn, SMTPServer)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		return client, nil
	}

	client, err := smtp.Dial(addr)
	if err != nil {
		return nil, err
	}

	if SMTPStartTLSEnabled {
		startTLSSupported, _ := client.Extension("STARTTLS")
		if !startTLSSupported {
			_ = client.Close()
			return nil, fmt.Errorf("SMTP server does not support STARTTLS")
		}
		if err := client.StartTLS(smtpTLSConfig()); err != nil {
			_ = client.Close()
			return nil, err
		}
	}

	return client, nil
}

// System notices use simple formatting and links. Rebuild those tokens rather
// than forwarding arbitrary markup. Keep unfamiliar input readable as text.
func systemEmailHTML(content string) string {
	if !strings.Contains(content, "<") {
		return content
	}
	tokens := xhtml.NewTokenizer(strings.NewReader(content))
	var body strings.Builder
	for {
		switch tokens.Next() {
		case xhtml.ErrorToken:
			if tokens.Err() != io.EOF || len(tokens.Raw()) != 0 {
				return html.EscapeString(content)
			}
			return body.String()
		case xhtml.TextToken:
			body.WriteString(html.EscapeString(string(tokens.Text())))
		case xhtml.StartTagToken, xhtml.EndTagToken, xhtml.SelfClosingTagToken:
			tag := tokens.Token()
			switch tag.Data {
			case "p", "strong", "br", "b", "i", "em", "span", "div", "ul", "ol", "li", "pre", "code", "blockquote":
				tag.Attr = nil
			case "a":
				if tag.Type == xhtml.EndTagToken {
					tag.Attr = nil
				} else if len(tag.Attr) != 1 || tag.Attr[0].Key != "href" || !systemEmailLink(tag.Attr[0].Val) {
					return html.EscapeString(content)
				}
			default:
				return html.EscapeString(content)
			}
			body.WriteString(tag.String())
		default:
			return html.EscapeString(content)
		}
	}
}

func systemEmailLink(link string) bool {
	u, err := url.Parse(link)
	if err != nil || strings.Contains(link, "\\") || u.User != nil {
		return false
	}
	if u.Scheme == "" {
		return strings.HasPrefix(link, "/") && !strings.HasPrefix(link, "//")
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

func writeSMTPMessage(w io.Writer, sender *mail.Address, recipients []string, subject, content string) error {
	_, err := fmt.Fprintf(w, "To: %s\r\nFrom: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: %s\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n",
		strings.Join(recipients, ",\r\n "), sender.String(), mime.BEncoding.Encode("UTF-8", subject),
		time.Now().Format(time.RFC1123Z), generateMessageID(sender))
	if err != nil {
		return err
	}
	// RFC 2045 section 6.8 limits a base64 line to 76 characters.
	encoded := base64.StdEncoding.EncodeToString([]byte(content))
	for len(encoded) > 0 {
		n := min(76, len(encoded))
		if _, err := io.WriteString(w, encoded[:n]+"\r\n"); err != nil {
			return err
		}
		encoded = encoded[n:]
	}
	return nil
}

// SendEmail delivers an HTML message. Callers escape dynamic text before
// inserting it into the localized template shared by SMTP and Resend.
func SendEmail(subject string, receiver string, content string) error {
	if strings.ContainsAny(receiver, "\r\n\x00") || strings.ContainsAny(SystemName, "\r\n\x00") {
		return NewMessage("Invalid email address")
	}
	if strings.ContainsAny(subject, "\r\n\x00") {
		return NewMessage("Invalid parameters")
	}
	content = systemEmailHTML(content)
	OptionMapRWMutex.RLock()
	provider := OptionMap["EmailProvider"]
	resendKey := OptionMap["ResendApiKey"]
	resendFrom := OptionMap["ResendFrom"]
	OptionMapRWMutex.RUnlock()
	// One selector controls delivery. Never fall back to a second provider:
	// a failed response does not prove that the first provider did not send.
	switch provider {
	case "resend":
		return sendResendEmail(resendKey, resendFrom, subject, receiver, content)
	case "", "smtp": // Preserve existing installations without a selector.
	default:
		return NewMessage("Email sending method must be SMTP or Resend")
	}
	if SMTPServer == "" && SMTPAccount == "" {
		return NewMessage("SMTP server is not configured")
	}
	from := SMTPFrom
	if from == "" { // for compatibility
		from = SMTPAccount
	}
	sender, err := mail.ParseAddress(from)
	if err != nil || strings.ContainsAny(from, "\r\n\x00") {
		return NewMessage("Invalid email address")
	}
	if sender.Name == "" {
		sender.Name = SystemName
	}
	var to, headers []string
	for address := range strings.SplitSeq(receiver, ";") {
		recipient, err := mail.ParseAddress(strings.TrimSpace(address))
		if err != nil {
			return NewMessage("Invalid email address")
		}
		to = append(to, recipient.Address)
		headers = append(headers, recipient.String())
	}
	auth := getSMTPAuth()
	addr := fmt.Sprintf("%s:%d", SMTPServer, SMTPPort)
	client, err := newSMTPClient(addr)
	if err != nil {
		return err
	}
	defer client.Close()
	if shouldAuthenticateSMTP() {
		if err = client.Auth(auth); err != nil {
			return err
		}
	}
	if err = client.Mail(sender.Address); err != nil {
		return err
	}
	for _, receiver := range to {
		if err = client.Rcpt(receiver); err != nil {
			return err
		}
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if err = writeSMTPMessage(w, sender, headers, subject, content); err != nil {
		return err
	}
	err = w.Close()
	if err != nil {
		return err
	}
	err = client.Quit()
	if err != nil {
		SysError(LogText("failed to send email to %s: %v", receiver, err))
	}
	return err
}
