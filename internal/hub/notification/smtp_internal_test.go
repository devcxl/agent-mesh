package notification

import (
	"context"
	"net"
	"net/smtp"
	"testing"
	"time"
)

func TestSTDMTPSendMailHonorsContext(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// Accept but never speak SMTP so the client blocks on the greeting.
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			defer conn.Close()
			<-time.After(5 * time.Second)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = (stdSMTPTransport{}).SendMail(ctx, ln.Addr().String(), smtp.Auth(nil), "from@example.invalid", []string{"to@example.invalid"}, []byte("Subject: x\r\n\r\nbody"))
	if err == nil {
		t.Fatal("expected SMTP send to fail on context deadline")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("SMTP send ignored context deadline: %v", elapsed)
	}
}
