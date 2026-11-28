package handlers

import (
	"errors"
	"net/smtp"
	"strings"
)

// mailer provides fields of email configuration for sending.
type mailer struct {
	Addr, Username, Password, From string
	Insecure                       bool
	To                             []string
}

// insecurePlainAuth implements SMTP PLAIN authentication that, unlike
// smtp.PlainAuth, does not refuse to transmit credentials when the
// connection to the server is not encrypted. It is used when the mailer
// is configured with insecure: true, so that operators can deliberately
// use an SMTP relay without TLS.
type insecurePlainAuth struct {
	username, password string
}

// Start begins the PLAIN authentication exchange. The initial response is
// the identity, username and password separated by NUL bytes, as defined
// in RFC 4616 section 2. The identity (authzid) is empty, matching the
// encoding used by smtp.PlainAuth, and defaults to the username.
func (a *insecurePlainAuth) Start(_ *smtp.ServerInfo) (string, []byte, error) {
	resp := []byte("\x00" + a.username + "\x00" + a.password)
	return "PLAIN", resp, nil
}

// Next completes the authentication exchange. PLAIN is a single
// message exchange, so no further server challenges are expected.
func (a *insecurePlainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected server challenge")
	}
	return nil, nil
}

// sendMail allows users to send email, only if mail parameters is configured correctly.
func (mail *mailer) sendMail(subject, message string) error {
	addr := strings.Split(mail.Addr, ":")
	if len(addr) != 2 {
		return errors.New("invalid Mail Address")
	}
	host := addr[0]
	msg := mail.message(subject, message)
	var auth smtp.Auth
	if mail.Insecure {
		auth = &insecurePlainAuth{
			username: mail.Username,
			password: mail.Password,
		}
	} else {
		auth = smtp.PlainAuth(
			"",
			mail.Username,
			mail.Password,
			host,
		)
	}
	err := smtp.SendMail(
		mail.Addr,
		auth,
		mail.From,
		mail.To,
		msg,
	)
	if err != nil {
		return err
	}
	return nil
}

// message builds the mail sent by sendMail. RFC 5322 separates the addresses
// of the To header with commas.
func (mail *mailer) message(subject, body string) []byte {
	return []byte("To: " + strings.Join(mail.To, ", ") +
		"\r\nFrom: " + mail.From +
		"\r\nSubject: " + subject +
		"\r\nContent-Type: text/plain\r\n\r\n" +
		body)
}
