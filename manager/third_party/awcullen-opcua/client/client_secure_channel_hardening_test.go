package client

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/awcullen/opcua/ua"
)

type failingWriteConn struct {
	net.Conn
	writeErr error
	closed   atomic.Bool
}

func (c *failingWriteConn) Write(p []byte) (int, error) {
	return 0, c.writeErr
}

func (c *failingWriteConn) Close() error {
	c.closed.Store(true)
	if c.Conn != nil {
		return c.Conn.Close()
	}
	return nil
}

type chunkedReaderConn struct {
	net.Conn
	r      io.Reader
	closed atomic.Bool
}

func (c *chunkedReaderConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func (c *chunkedReaderConn) Close() error {
	c.closed.Store(true)
	return nil
}

func TestNewClientSecureChannelNonRSACertDoesNotPanic(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "ECDSA Server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	ch := newClientSecureChannel(
		ua.ApplicationDescription{}, nil, nil,
		"opc.tcp://127.0.0.1:4840",
		ua.SecurityPolicyURIBasic256Sha256,
		ua.MessageSecurityModeSignAndEncrypt,
		der,
		1000, "", "", "", "", "",
		true, true, true, true,
		1000, 0, 60000, 65536, 65536, 16, false,
	)
	if ch.remotePublicKey != nil {
		t.Fatalf("remotePublicKey = %v, want nil for non-RSA cert", ch.remotePublicKey)
	}
}

func TestClientSecureChannelCloseAlwaysClosesConnOnError(t *testing.T) {
	writeErr := errors.New("simulated write failure")
	conn := &failingWriteConn{writeErr: writeErr}
	ch := newClientSecureChannel(
		ua.ApplicationDescription{}, nil, nil,
		"opc.tcp://127.0.0.1:4840",
		ua.SecurityPolicyURINone,
		ua.MessageSecurityModeNone,
		nil,
		1000, "", "", "", "", "",
		true, true, true, true,
		1000, 0, 60000, 65536, 65536, 16, false,
	)
	ch.conn = conn
	ch.securityPolicy = new(ua.SecurityPolicyNone)
	ch.pendingResponseCh = make(chan *ua.ServiceOperation, 4)
	ch.closed = make(chan struct{})

	err := ch.Close(context.Background())
	if !errors.Is(err, writeErr) {
		t.Fatalf("Close() err = %v, want %v", err, writeErr)
	}
	if !conn.closed.Load() {
		t.Fatal("Close() did not close underlying conn after send error")
	}
	if !ch.IsClosing() {
		t.Fatal("IsClosing() = false after Close()")
	}
}

func TestClientSecureChannelReadBoundsChecks(t *testing.T) {
	t.Run("buffer shorter than 8 bytes rejected", func(t *testing.T) {
		ch := &clientSecureChannel{conn: &chunkedReaderConn{r: bytes.NewReader(make([]byte, 16))}}
		if _, err := ch.Read(make([]byte, 4)); err != ua.BadDecodingError {
			t.Fatalf("Read(len<8) err = %v, want %s", err, ua.BadDecodingError)
		}
	})

	t.Run("chunk length smaller than 8 bytes rejected", func(t *testing.T) {
		hdr := make([]byte, 8)
		binary.LittleEndian.PutUint32(hdr[0:4], ua.MessageTypeFinal)
		binary.LittleEndian.PutUint32(hdr[4:8], 4)
		ch := &clientSecureChannel{conn: &chunkedReaderConn{r: bytes.NewReader(hdr)}}
		if _, err := ch.Read(make([]byte, 64)); err != ua.BadDecodingError {
			t.Fatalf("Read(count<8) err = %v, want %s", err, ua.BadDecodingError)
		}
	})

	t.Run("chunk length exceeding len(p) but within cap(p) rejected", func(t *testing.T) {
		frame := make([]byte, 32)
		binary.LittleEndian.PutUint32(frame[0:4], ua.MessageTypeFinal)
		binary.LittleEndian.PutUint32(frame[4:8], 32)
		backing := make([]byte, 16, 64)
		ch := &clientSecureChannel{conn: &chunkedReaderConn{r: bytes.NewReader(frame)}}
		if _, err := ch.Read(backing); err != ua.BadDecodingError {
			t.Fatalf("Read(count>len(p) && count<=cap(p)) err = %v, want %s", err, ua.BadDecodingError)
		}
	})

	t.Run("valid chunk read succeeds", func(t *testing.T) {
		frame := make([]byte, 12)
		binary.LittleEndian.PutUint32(frame[0:4], ua.MessageTypeFinal)
		binary.LittleEndian.PutUint32(frame[4:8], 12)
		copy(frame[8:12], []byte{1, 2, 3, 4})
		buf := make([]byte, 32)
		ch := &clientSecureChannel{conn: &chunkedReaderConn{r: bytes.NewReader(frame)}}
		n, err := ch.Read(buf)
		if err != nil || n != 12 {
			t.Fatalf("Read(valid) = (%d, %v), want (12, nil)", n, err)
		}
		if !bytes.Equal(buf[:12], frame) {
			t.Fatalf("Read(valid) payload mismatch")
		}
	})
}

func TestClientSecureChannelTokenAndClosingConcurrency(t *testing.T) {
	ch := newClientSecureChannel(
		ua.ApplicationDescription{}, nil, nil,
		"opc.tcp://127.0.0.1:4840",
		ua.SecurityPolicyURINone,
		ua.MessageSecurityModeNone,
		nil,
		1000, "", "", "", "", "",
		true, true, true, true,
		1000, 0, 60000, 65536, 65536, 16, false,
	)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := uint32(1); i <= 200; i++ {
			ch.tokenLock.Lock()
			ch.channelID = i
			ch.tokenID = i
			ch.tokenRenewalTime = time.Now().Add(time.Minute)
			ch.tokenLock.Unlock()
			ch.closing.Store(i%2 == 0)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			ch.tokenLock.RLock()
			_ = ch.channelID
			_ = ch.tokenID
			ch.tokenLock.RUnlock()
			_ = ch.IsClosing()
		}
	}()
	wg.Wait()
}
