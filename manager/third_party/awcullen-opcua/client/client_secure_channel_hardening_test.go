package client

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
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

func (c *failingWriteConn) SetDeadline(time.Time) error      { return nil }
func (c *failingWriteConn) SetReadDeadline(time.Time) error  { return nil }
func (c *failingWriteConn) SetWriteDeadline(time.Time) error { return nil }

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

func (c *chunkedReaderConn) SetDeadline(time.Time) error      { return nil }
func (c *chunkedReaderConn) SetReadDeadline(time.Time) error  { return nil }
func (c *chunkedReaderConn) SetWriteDeadline(time.Time) error { return nil }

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
	ch.pendingResponses = make(map[uint32]*ua.ServiceOperation)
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

func TestClientSecureChannelPendingCleanupClosedAndNamespaceLockOrder(t *testing.T) {
	// 1. Closed channel returns immediately without deadlocking even across >32 calls.
	closedCh := newClientSecureChannel(
		ua.ApplicationDescription{}, nil, nil,
		"opc.tcp://127.0.0.1:4840",
		ua.SecurityPolicyURINone,
		ua.MessageSecurityModeNone,
		nil,
		1000, "", "", "", "", "",
		true, true, true, true,
		1000, 0, 60000, 65536, 65536, 16, false,
	)
	closedCh.securityPolicy = new(ua.SecurityPolicyNone)
	closedCh.pendingResponses = make(map[uint32]*ua.ServiceOperation)
	closedCh.closed = make(chan struct{})
	close(closedCh.closed)
	for i := 0; i < 64; i++ {
		if _, err := closedCh.Request(context.Background(), &ua.ReadRequest{}); err != ua.BadSecureChannelClosed {
			t.Fatalf("Request on closed channel err = %v, want %s", err, ua.BadSecureChannelClosed)
		}
	}

	// 2. Timeout cleans up pendingResponses map entry without leaking.
	clientConn, serverConn := net.Pipe()
	defer clientConn.Close()
	defer serverConn.Close()
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := serverConn.Read(buf); err != nil {
				return
			}
		}
	}()
	ch := newClientSecureChannel(
		ua.ApplicationDescription{}, nil, nil,
		"opc.tcp://127.0.0.1:4840",
		ua.SecurityPolicyURINone,
		ua.MessageSecurityModeNone,
		nil,
		1000, "", "", "", "", "",
		true, true, true, true,
		50, 0, 60000, 65536, 65536, 16, false,
	)
	ch.conn = clientConn
	ch.securityPolicy = new(ua.SecurityPolicyNone)
	ch.pendingResponses = make(map[uint32]*ua.ServiceOperation)
	ch.closed = make(chan struct{})
	ch.tokenID = 1
	ch.channelID = 1

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := ch.Request(ctx, &ua.ReadRequest{}); err != ua.BadRequestTimeout {
		t.Fatalf("timed-out Request err = %v, want %s", err, ua.BadRequestTimeout)
	}
	ch.pendingMu.Lock()
	leaked := len(ch.pendingResponses)
	ch.pendingMu.Unlock()
	if leaked != 0 {
		t.Fatalf("pendingResponses leaked %d entries after timeout", leaked)
	}

	// 3. NamespaceURIs/ServerURIs do not invert lock with ch.Lock() (Close).
	ch.Lock()
	done := make(chan struct{})
	go func() {
		_ = ch.NamespaceURIs()
		_ = ch.ServerURIs()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		ch.Unlock()
		t.Fatal("NamespaceURIs blocked while channel Lock was held")
	}
	ch.Unlock()

	// 4. expectResponse safely returns BadUnknownResponse on mismatched type without panicking.
	if _, err := expectResponse[*ua.ReadResponse](&ua.WriteResponse{}, nil); err != ua.BadUnknownResponse {
		t.Fatalf("expectResponse mismatch err = %v, want %s", err, ua.BadUnknownResponse)
	}
}

func TestClientSecureChannelReadResponseCommitsKeysOnlyAfterHMAC(t *testing.T) {
	policy := new(ua.SecurityPolicyBasic256Sha256)
	ch := newClientSecureChannel(
		ua.ApplicationDescription{}, nil, nil,
		"opc.tcp://127.0.0.1:4840",
		ua.SecurityPolicyURIBasic256Sha256,
		ua.MessageSecurityModeSignAndEncrypt,
		nil,
		1000, "", "", "", "", "",
		true, true, true, true,
		1000, 0, 60000, 65536, 65536, 16, false,
	)
	ch.securityPolicy = policy
	ch.channelID = 7
	ch.tokenID = 2
	ch.receivingTokenID = 1
	ch.localNonce = bytes.Repeat([]byte{0x11}, 32)
	ch.remoteNonce = bytes.Repeat([]byte{0x22}, 32)

	// Build an encrypted response frame for tokenID=2 with a corrupted HMAC.
	sigKeySize := policy.SymSignatureKeySize()
	encKeySize := policy.SymEncryptionKeySize()
	ivSize := policy.SymEncryptionBlockSize()
	km := calculatePSHA(ch.localNonce, ch.remoteNonce, sigKeySize+encKeySize+ivSize, policy.PolicyURI())
	signKey := km[:sigKeySize]
	encKey := km[sigKeySize : sigKeySize+encKeySize]
	iv := km[sigKeySize+encKeySize:]
	mac := policy.SymHMACFactory(signKey)
	block, err := aes.NewCipher(encKey)
	if err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	benc := ua.NewBinaryEncoder(&body, ua.NewEncodingContext())
	_ = benc.WriteNodeID(ua.ObjectIDReadResponseEncodingDefaultBinary)
	_ = benc.Encode(&ua.ReadResponse{})

	sigSize := policy.SymSignatureSize()
	unpadded := sequenceHeaderSize + body.Len() + 1 + sigSize
	padSize := (ivSize - (unpadded % ivSize)) % ivSize
	chunkSize := 16 + unpadded + padSize
	var frame bytes.Buffer
	fenc := ua.NewBinaryEncoder(&frame, ua.NewEncodingContext())
	_ = fenc.WriteUInt32(ua.MessageTypeFinal)
	_ = fenc.WriteUInt32(uint32(chunkSize))
	_ = fenc.WriteUInt32(ch.channelID)
	_ = fenc.WriteUInt32(2)
	_ = fenc.WriteUInt32(1)
	_ = fenc.WriteUInt32(1)
	_, _ = frame.Write(body.Bytes())
	for i := 0; i <= padSize; i++ {
		_ = fenc.WriteByte(byte(padSize))
	}
	raw := frame.Bytes()
	mac.Reset()
	_, _ = mac.Write(raw)
	sig := mac.Sum(nil)
	sig[0] ^= 0xFF
	raw = append(raw, sig...)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(raw[16:], raw[16:])

	ch.conn = &chunkedReaderConn{r: bytes.NewReader(raw)}
	if _, status := ch.readResponse(); status != ua.BadSecurityChecksFailed {
		t.Fatalf("readResponse(corrupt HMAC) status = %s, want %s", status, ua.BadSecurityChecksFailed)
	}
	if ch.receivingTokenID != 1 {
		t.Fatalf("receivingTokenID mutated to %d before HMAC verification", ch.receivingTokenID)
	}
}
