// Copyright 2021 Converter Systems LLC. All rights reserved.

package client

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"log"
	"math"
	"net"
	"net/url"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/awcullen/opcua/ua"
	"github.com/djherbis/buffer"
)

const (
	// defaultTimeoutHint is the default number of milliseconds before a request is cancelled. (15 sec)
	defaultTimeoutHint uint32 = 15000
	// defaultDiagnosticsHint is the default diagnostic hint that is sent in a request. (None)
	defaultDiagnosticsHint uint32 = 0x00000000
	// defaultTokenRequestedLifetime is the default number of milliseconds before a security token is expired. (60 min)
	defaultTokenRequestedLifetime uint32 = 3600000
	// defaultConnectTimeout is the default number of milliseconds to wait for a connection response. (15 sec)
	defaultConnectTimeout int64 = 15000
	// defaultSessionTimeout the default number of milliseconds that the session will remain open without activity. (2 min)
	defaultSessionTimeout float64 = 120 * 1000
	// protocolVersion documents the version of binary protocol that this library supports.
	protocolVersion uint32 = 0
	// defaultMaxBufferSize is the default limit on the size of the send and receive buffers.
	defaultMaxBufferSize uint32 = 64 * 1024
	// defaultMaxMessageSize is the default limit on the size of messages that may be accepted.
	defaultMaxMessageSize uint32 = 64 * 1024 * 1024
	// defaultMaxChunkCount is the default limit on the number of message chunks that may be accepted.
	defaultMaxChunkCount uint32 = 4 * 1024
	// sequenceHeaderSize is the size of the sequence header
	sequenceHeaderSize int = 8
	// the length of nonce in bytes.
	nonceLength int = 32
	// defaultClientWriteTimeout bounds socket writes so a stalled server cannot hang client calls.
	defaultClientWriteTimeout = 10 * time.Second
)

// clientSecureChannel implements a secure channel for binary data over Tcp.
type clientSecureChannel struct {
	sync.RWMutex
	localDescription                     ua.ApplicationDescription
	timeoutHint                          uint32
	diagnosticsHint                      uint32
	tokenRequestedLifetime               uint32
	endpointURL                          string
	receiveBufferSize                    uint32
	sendBufferSize                       uint32
	maxRequestMessageSize                uint32
	maxRequestChunkCount                 uint32
	maxResponseMessageSize               uint32
	maxResponseChunkCount                uint32
	conn                                 net.Conn
	connectTimeout                       int64
	trustedCertsPath                     string
	trustedCRLsPath                      string
	issuerCertsPath                      string
	issuerCRLsPath                       string
	rejectedCertsPath                    string
	suppressHostNameInvalid              bool
	suppressCertificateExpired           bool
	suppressCertificateChainIncomplete   bool
	suppressCertificateRevocationUnknown bool
	//
	localCertificate           []byte
	remoteCertificate          []byte
	remoteApplicationURI       string
	localPrivateKey            *rsa.PrivateKey
	remotePublicKey            *rsa.PublicKey
	localPrivateKeySize        int
	remotePublicKeySize        int
	remoteThumbprint           [20]byte
	localNonce                 []byte
	remoteNonce                []byte
	channelID                  uint32
	tokenID                    uint32
	tokenLock                  sync.RWMutex
	metaMu                     sync.RWMutex
	authenticationToken        ua.NodeID
	securityPolicyURI          string
	securityPolicy             ua.SecurityPolicy
	securityMode               ua.MessageSecurityMode
	namespaceURIs              []string
	serverURIs                 []string
	closed                     chan struct{}
	statusCode                 ua.StatusCode
	sendingSemaphore           sync.Mutex
	receivingSemaphore         sync.Mutex
	pendingMu                  sync.Mutex
	pendingResponses           map[uint32]*ua.ServiceOperation
	closing                    atomic.Bool
	requestHandle              uint32
	sequenceNumber             uint32
	sendingTokenID             uint32
	receivingTokenID           uint32
	localSigningKey            []byte
	localEncryptingKey         []byte
	localInitializationVector  []byte
	remoteSigningKey           []byte
	remoteEncryptingKey        []byte
	remoteInitializationVector []byte
	tokenRenewalTime           time.Time
	symSignHMAC                hash.Hash
	symVerifyHMAC              hash.Hash
	symEncryptingBlockCipher   cipher.Block
	symDecryptingBlockCipher   cipher.Block
	bytesPool                  sync.Pool
	bufferPool                 buffer.PoolAt
	trace                      bool
}

// newClientSecureChannel initializes a new instance of the secure channel.
func newClientSecureChannel(
	localDescription ua.ApplicationDescription,
	localCertificate []byte,
	localPrivateKey *rsa.PrivateKey,
	endpointURL string,
	securityPolicyURI string,
	securityMode ua.MessageSecurityMode,
	remoteCertificate []byte,
	connectTimeout int64,
	trustedCertsPath string,
	trustedCRLsPath string,
	issuerCertsPath string,
	issuerCRLsPath string,
	rejectedCertsPath string,
	suppressHostNameInvalid bool,
	suppressCertificateExpired bool,
	suppressCertificateChainIncomplete bool,
	suppressCertificateRevocationUnknown bool,
	timeoutHint uint32,
	diagnosticsHint uint32,
	tokenLifetime uint32,
	maxBufferSize uint32,
	maxMessageSize uint32,
	maxChunkCount uint32,
	trace bool,
) *clientSecureChannel {

	ch := &clientSecureChannel{
		localDescription:                     localDescription,
		endpointURL:                          endpointURL,
		securityPolicyURI:                    securityPolicyURI,
		securityMode:                         securityMode,
		localCertificate:                     localCertificate,
		localPrivateKey:                      localPrivateKey,
		remoteCertificate:                    remoteCertificate,
		namespaceURIs:                        []string{"http://opcfoundation.org/UA/"},
		serverURIs:                           []string{},
		connectTimeout:                       connectTimeout,
		trustedCertsPath:                     trustedCertsPath,
		trustedCRLsPath:                      trustedCRLsPath,
		issuerCertsPath:                      issuerCertsPath,
		issuerCRLsPath:                       issuerCRLsPath,
		rejectedCertsPath:                    rejectedCertsPath,
		suppressHostNameInvalid:              suppressHostNameInvalid,
		suppressCertificateExpired:           suppressCertificateExpired,
		suppressCertificateChainIncomplete:   suppressCertificateChainIncomplete,
		suppressCertificateRevocationUnknown: suppressCertificateRevocationUnknown,
		timeoutHint:                          timeoutHint,
		diagnosticsHint:                      diagnosticsHint,
		tokenRequestedLifetime:               tokenLifetime,
		receiveBufferSize:                    maxBufferSize,
		sendBufferSize:                       maxBufferSize,
		maxResponseMessageSize:               maxMessageSize,
		maxResponseChunkCount:                maxChunkCount,
		bytesPool:                            sync.Pool{New: func() any { s := make([]byte, maxBufferSize); return &s }},
		bufferPool:                           buffer.NewMemPoolAt(int64(maxBufferSize)),
		trace:                                trace,
	}
	if certs, err := x509.ParseCertificates(ch.remoteCertificate); err == nil && len(certs) > 0 {
		if pub, ok := certs[0].PublicKey.(*rsa.PublicKey); ok {
			ch.remotePublicKey = pub
		}
		ch.remoteThumbprint = sha1.Sum(certs[0].Raw)
	}
	return ch
}

// EndpointURL gets the URL of the remote endpoint.
func (ch *clientSecureChannel) EndpointURL() string {
	return ch.endpointURL
}

// AuthenticationToken gets the authentication token.
func (ch *clientSecureChannel) AuthenticationToken() ua.NodeID {
	ch.metaMu.RLock()
	defer ch.metaMu.RUnlock()
	return ch.authenticationToken
}

// SetAuthenticationToken sets the authentication token.
func (ch *clientSecureChannel) SetAuthenticationToken(value ua.NodeID) {
	ch.metaMu.Lock()
	defer ch.metaMu.Unlock()
	ch.authenticationToken = value
}

// NamespaceURIs gets the namespace uris.
func (ch *clientSecureChannel) NamespaceURIs() []string {
	ch.metaMu.RLock()
	defer ch.metaMu.RUnlock()
	return append([]string(nil), ch.namespaceURIs...)
}

// SetNamespaceURIs sets the namespace uris.
func (ch *clientSecureChannel) SetNamespaceURIs(value []string) {
	ch.metaMu.Lock()
	defer ch.metaMu.Unlock()
	ch.namespaceURIs = append([]string(nil), value...)
}

// ServerURIs gets the server uris.
func (ch *clientSecureChannel) ServerURIs() []string {
	ch.metaMu.RLock()
	defer ch.metaMu.RUnlock()
	return append([]string(nil), ch.serverURIs...)
}

// SetServerURIs sets the server uris.
func (ch *clientSecureChannel) SetServerURIs(value []string) {
	ch.metaMu.Lock()
	defer ch.metaMu.Unlock()
	ch.serverURIs = append([]string(nil), value...)
}

func (ch *clientSecureChannel) addPendingResponse(handle uint32, op *ua.ServiceOperation) bool {
	ch.pendingMu.Lock()
	defer ch.pendingMu.Unlock()
	if ch.closed != nil {
		select {
		case <-ch.closed:
			return false
		default:
		}
	}
	if ch.pendingResponses == nil {
		ch.pendingResponses = make(map[uint32]*ua.ServiceOperation)
	}
	ch.pendingResponses[handle] = op
	return true
}

func (ch *clientSecureChannel) removePendingResponse(handle uint32) {
	ch.pendingMu.Lock()
	delete(ch.pendingResponses, handle)
	ch.pendingMu.Unlock()
}

// Request sends a service request to the server and returns the response.
func (ch *clientSecureChannel) Request(ctx context.Context, req ua.ServiceRequest) (ua.ServiceResponse, error) {
	if ch.closed == nil {
		return nil, ua.BadSecureChannelClosed
	}
	select {
	case <-ch.closed:
		return nil, ua.BadSecureChannelClosed
	case <-ctx.Done():
		return nil, ua.BadRequestTimeout
	default:
	}
	header := req.Header()
	header.Timestamp = time.Now()
	header.RequestHandle = ch.getNextRequestHandle()
	header.AuthenticationToken = ch.AuthenticationToken()
	if header.TimeoutHint == 0 {
		header.TimeoutHint = defaultTimeoutHint
	}
	var operation = ua.NewServiceOperation(req, make(chan ua.ServiceResponse, 1))
	if !ch.addPendingResponse(header.RequestHandle, operation) {
		return nil, ua.BadSecureChannelClosed
	}
	defer ch.removePendingResponse(header.RequestHandle)
	reqCtx, cancel := context.WithDeadline(ctx, header.Timestamp.Add(time.Duration(header.TimeoutHint)*time.Millisecond))
	defer cancel()
	err := ch.sendRequest(reqCtx, operation)
	if err != nil {
		return nil, err
	}
	select {
	case res := <-operation.ResponseCh():
		if sr := res.Header().ServiceResult; sr != ua.Good {
			return nil, sr
		}
		return res, nil
	case <-reqCtx.Done():
		return nil, ua.BadRequestTimeout
	case <-ch.closed:
		return nil, ua.BadSecureChannelClosed
	}
}

// Open opens the channel.
func (ch *clientSecureChannel) Open(ctx context.Context) error {
	ch.Lock()
	defer ch.Unlock()

	remoteURL, err := url.Parse(ch.endpointURL)
	if err != nil {
		return err
	}

	if len(ch.remoteCertificate) > 0 {
		certs, err := x509.ParseCertificates(ch.remoteCertificate)
		if err != nil || len(certs) == 0 {
			return ua.BadSecurityChecksFailed
		}
		err = ua.ValidateCertificateWithApplicationURI(
			certs,
			[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			remoteURL.Hostname(),
			ch.remoteApplicationURI,
			ch.trustedCertsPath,
			ch.trustedCRLsPath,
			ch.issuerCertsPath,
			ch.issuerCRLsPath,
			ch.rejectedCertsPath,
			ch.suppressHostNameInvalid,
			ch.suppressCertificateExpired,
			ch.suppressCertificateChainIncomplete,
			ch.suppressCertificateRevocationUnknown,
		)
		if err != nil {
			return err
		}
	}

	dialer := &net.Dialer{Timeout: time.Duration(ch.connectTimeout) * time.Millisecond}
	ch.conn, err = dialer.DialContext(ctx, "tcp", remoteURL.Host)
	if err != nil {
		return err
	}
	ch.closing.Store(false)
	opened := false
	defer func() {
		if !opened && ch.conn != nil {
			_ = ch.conn.Close()
		}
	}()

	buf := *(ch.bytesPool.Get().(*[]byte))
	defer ch.bytesPool.Put(&buf)
	var writer = ua.NewWriter(buf)
	var enc = ua.NewBinaryEncoder(writer, ch)
	enc.WriteUInt32(ua.MessageTypeHello)
	enc.WriteUInt32(uint32(32 + len(ch.endpointURL)))
	enc.WriteUInt32(protocolVersion)
	enc.WriteUInt32(ch.receiveBufferSize)
	enc.WriteUInt32(ch.sendBufferSize)
	enc.WriteUInt32(ch.maxResponseMessageSize)
	enc.WriteUInt32(ch.maxResponseChunkCount)
	enc.WriteString(ch.endpointURL)
	_, err = ch.Write(writer.Bytes())
	if err != nil {
		return err
	}

	// if ch.trace {
	//   log.Printf("Hello{\"Version\":%d,\"ReceiveBufferSize\":%d,\"SendBufferSize\":%d,\"MaxMessageSize\":%d,\"MaxChunkCount\":%d,\"EndpointURL\":\"%s\"}\n", protocolVersion, ch.receiveBufferSize, ch.sendBufferSize, ch.maxResponseMessageSize, ch.maxResponseChunkCount, ch.endpointURL)
	// }

	count, err := ch.Read(buf)
	if err != nil {
		return err
	}

	var reader = bytes.NewReader(buf[:count])
	var dec = ua.NewBinaryDecoder(reader, ch)
	var msgType uint32
	if err := dec.ReadUInt32(&msgType); err != nil {
		return err
	}
	var msgLen uint32
	if err := dec.ReadUInt32(&msgLen); err != nil {
		return err
	}

	switch msgType {
	case ua.MessageTypeAck:
		if msgLen < 28 {
			return ua.BadDecodingError
		}
		var remoteProtocolVersion uint32
		if err := dec.ReadUInt32(&remoteProtocolVersion); err != nil {
			return err
		}
		if remoteProtocolVersion < protocolVersion {
			return ua.BadProtocolVersionUnsupported
		}
		// read the remote receiveBufferSize into the local sendBufferSize
		if err := dec.ReadUInt32(&ch.sendBufferSize); err != nil {
			return err
		}
		// read the remote sendBufferSize into the local receiveBufferSize
		if err := dec.ReadUInt32(&ch.receiveBufferSize); err != nil {
			return err
		}
		if err := dec.ReadUInt32(&ch.maxRequestMessageSize); err != nil {
			return err
		}
		if err := dec.ReadUInt32(&ch.maxRequestChunkCount); err != nil {
			return err
		}
		// if ch.trace {
		//  log.Printf("Ack{\"Version\":%d,\"ReceiveBufferSize\":%d,\"SendBufferSize\":%d,\"MaxMessageSize\":%d,\"MaxChunkCount\":%d}\n", remoteProtocolVersion, ch.sendBufferSize, ch.receiveBufferSize, ch.maxReqMessageSize, ch.maxReqChunkCount)
		// }

	case ua.MessageTypeError:
		if msgLen < 16 {
			return ua.BadDecodingError
		}
		var remoteCode uint32
		if err := dec.ReadUInt32(&remoteCode); err != nil {
			return err
		}
		var unused string
		if err = dec.ReadString(&unused); err != nil {
			return err
		}
		return ua.StatusCode(remoteCode)

	default:
		return ua.BadDecodingError
	}

	// setSecurityPolicy
	switch ch.securityPolicyURI {
	case ua.SecurityPolicyURINone:
		ch.securityPolicy = new(ua.SecurityPolicyNone)

	case ua.SecurityPolicyURIBasic128Rsa15:
		ch.securityPolicy = new(ua.SecurityPolicyBasic128Rsa15)

	case ua.SecurityPolicyURIBasic256:
		ch.securityPolicy = new(ua.SecurityPolicyBasic256)

	case ua.SecurityPolicyURIBasic256Sha256:
		ch.securityPolicy = new(ua.SecurityPolicyBasic256Sha256)

	case ua.SecurityPolicyURIAes128Sha256RsaOaep:
		ch.securityPolicy = new(ua.SecurityPolicyAes128Sha256RsaOaep)

	case ua.SecurityPolicyURIAes256Sha256RsaPss:
		ch.securityPolicy = new(ua.SecurityPolicyAes256Sha256RsaPss)

	default:
		return ua.BadSecurityPolicyRejected
	}

	ch.localSigningKey = make([]byte, ch.securityPolicy.SymSignatureKeySize())
	ch.localEncryptingKey = make([]byte, ch.securityPolicy.SymEncryptionKeySize())
	ch.localInitializationVector = make([]byte, ch.securityPolicy.SymEncryptionBlockSize())
	ch.remoteSigningKey = make([]byte, ch.securityPolicy.SymSignatureKeySize())
	ch.remoteEncryptingKey = make([]byte, ch.securityPolicy.SymEncryptionKeySize())
	ch.remoteInitializationVector = make([]byte, ch.securityPolicy.SymEncryptionBlockSize())

	switch ch.securityMode {
	case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
		if ch.localPrivateKey == nil {
			return ua.BadSecurityChecksFailed
		}
		ch.localPrivateKeySize = ch.localPrivateKey.Size()
		if ch.remotePublicKey == nil {
			return ua.BadSecurityChecksFailed
		}
		ch.remotePublicKeySize = ch.remotePublicKey.Size()
	}

	ch.pendingMu.Lock()
	ch.pendingResponses = make(map[uint32]*ua.ServiceOperation)
	ch.pendingMu.Unlock()
	ch.closed = make(chan struct{})
	ch.tokenLock.Lock()
	ch.channelID = 0
	ch.tokenID = 0
	ch.sendingTokenID = 0
	ch.receivingTokenID = 0
	ch.tokenRenewalTime = time.Time{}
	ch.tokenLock.Unlock()

	go ch.responseWorker()

	request := &ua.OpenSecureChannelRequest{
		ClientProtocolVersion: protocolVersion,
		RequestType:           ua.SecurityTokenRequestTypeIssue,
		SecurityMode:          ch.securityMode,
		ClientNonce:           ua.ByteString(getNextNonce(ch.securityPolicy.NonceSize())),
		RequestedLifetime:     ch.tokenRequestedLifetime,
	}
	res, err := ch.Request(ctx, request)
	if err != nil {
		return err
	}
	response, ok := res.(*ua.OpenSecureChannelResponse)
	if !ok {
		return ua.BadUnknownResponse
	}
	if response.ServerProtocolVersion < protocolVersion {
		return ua.BadProtocolVersionUnsupported
	}

	ch.tokenLock.Lock()
	ch.tokenRenewalTime = time.Now().Add(time.Duration(response.SecurityToken.RevisedLifetime*75/100) * time.Millisecond)
	ch.channelID = response.SecurityToken.ChannelID
	ch.tokenID = response.SecurityToken.TokenID
	ch.localNonce = []byte(request.ClientNonce)
	ch.remoteNonce = []byte(response.ServerNonce)
	ch.tokenLock.Unlock()
	opened = true
	return nil
}

// Close closes the channel.
func (ch *clientSecureChannel) Close(ctx context.Context) error {
	ch.Lock()
	defer ch.Unlock()
	ch.closing.Store(true)
	if ch.conn != nil {
		defer ch.conn.Close()
	}
	ch.pendingMu.Lock()
	initialized := ch.pendingResponses != nil
	ch.pendingMu.Unlock()
	if !initialized || ch.closed == nil {
		return nil
	}
	_, err := ch.Request(ctx, &ua.CloseSecureChannelRequest{})
	if err != nil && err != ua.BadSecureChannelClosed {
		return err
	}
	return nil
}

// Abort closes the channel abruptly.
func (ch *clientSecureChannel) Abort(ctx context.Context) error {
	ch.Lock()
	defer ch.Unlock()
	ch.closing.Store(true)
	if ch.conn != nil {
		ch.conn.Close()
	}
	return nil
}

// IsClosing returns true when the channel is closing.
func (ch *clientSecureChannel) IsClosing() bool {
	return ch.closing.Load()
}

// sendRequest sends the service request on transport channel.
func (ch *clientSecureChannel) sendRequest(ctx context.Context, op *ua.ServiceOperation) error {
	// Check if time to renew security token.
	shouldRenew := false
	ch.tokenLock.Lock()
	if !ch.tokenRenewalTime.IsZero() && time.Now().After(ch.tokenRenewalTime) {
		ch.tokenRenewalTime = ch.tokenRenewalTime.Add(60000 * time.Millisecond)
		shouldRenew = true
	}
	ch.tokenLock.Unlock()
	if shouldRenew {
		ch.renewToken(ctx)
	}

	ch.sendingSemaphore.Lock()
	defer ch.sendingSemaphore.Unlock()

	req := op.Request()

	if ch.trace {
		b, _ := json.MarshalIndent(req, "", " ")
		log.Printf("%s%s", reflect.TypeOf(req).Elem().Name(), b)
	}

	switch req := req.(type) {
	case *ua.OpenSecureChannelRequest:
		err := ch.sendOpenSecureChannelRequest(ctx, req)
		if err != nil {
			return err
		}
	case *ua.CloseSecureChannelRequest:
		err := ch.sendCloseSecureChannelRequest(ctx, req)
		if err != nil {
			return err
		}
		// send a success response to ourselves (the server will just close it's socket).
		select {
		case op.ResponseCh() <- &ua.CloseSecureChannelResponse{ResponseHeader: ua.ResponseHeader{RequestHandle: req.RequestHandle, Timestamp: time.Now()}}:
		default:
		}
	default:
		err := ch.sendServiceRequest(ctx, req)
		if err != nil {
			return err
		}
	}
	return nil
}

// sendOpenSecureChannelRequest sends open secure channel service request on transport channel.
func (ch *clientSecureChannel) sendOpenSecureChannelRequest(ctx context.Context, request *ua.OpenSecureChannelRequest) error {
	var bodyStream = buffer.NewPartitionAt(ch.bufferPool)
	defer bodyStream.Reset()

	var sendBuffer = *(ch.bytesPool.Get().(*[]byte))
	defer ch.bytesPool.Put(&sendBuffer)

	var bodyEncoder = ua.NewBinaryEncoder(bodyStream, ch)

	if err := bodyEncoder.WriteNodeID(ua.ObjectIDOpenSecureChannelRequestEncodingDefaultBinary); err != nil {
		return ua.BadEncodingError
	}

	if err := bodyEncoder.Encode(request); err != nil {
		return ua.BadEncodingError
	}

	if i := int64(ch.maxRequestMessageSize); i > 0 && bodyStream.Len() > i {
		return ua.BadRequestTooLarge
	}

	// write chunks
	var chunkCount int
	var bodyCount = int(bodyStream.Len())

	for bodyCount > 0 {
		chunkCount++
		if i := int(ch.maxRequestChunkCount); i > 0 && chunkCount > i {
			return ua.BadRequestTooLarge
		}

		// plan
		var plainHeaderSize int
		var signatureSize int
		var paddingHeaderSize int
		var maxBodySize int
		var bodySize int
		var paddingSize int
		var chunkSize int
		var cipherTextBlockSize int
		var plainTextBlockSize int
		switch ch.securityMode {
		case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
			plainHeaderSize = 16 + len(ch.securityPolicyURI) + 28 + len(ch.localCertificate)
			signatureSize = ch.localPrivateKeySize
			cipherTextBlockSize = ch.remotePublicKeySize
			plainTextBlockSize = cipherTextBlockSize - ch.securityPolicy.RSAPaddingSize()
			if cipherTextBlockSize <= 0 || plainTextBlockSize <= 0 {
				return ua.BadSecurityChecksFailed
			}
			if cipherTextBlockSize > 256 {
				paddingHeaderSize = 2
			} else {
				paddingHeaderSize = 1
			}
			maxBodySize = (((int(ch.sendBufferSize) - plainHeaderSize) / cipherTextBlockSize) * plainTextBlockSize) - sequenceHeaderSize - paddingHeaderSize - signatureSize
			if maxBodySize <= 0 {
				return ua.BadEncodingError
			}
			if bodyCount < maxBodySize {
				bodySize = bodyCount
				paddingSize = (plainTextBlockSize - ((sequenceHeaderSize + bodySize + paddingHeaderSize + signatureSize) % plainTextBlockSize)) % plainTextBlockSize
			} else {
				bodySize = maxBodySize
				paddingSize = 0
			}
			chunkSize = plainHeaderSize + (((sequenceHeaderSize + bodySize + paddingSize + paddingHeaderSize + signatureSize) / plainTextBlockSize) * cipherTextBlockSize)

		default:
			plainHeaderSize = 16 + len(ch.securityPolicyURI) + 8
			signatureSize = 0
			cipherTextBlockSize = 1
			plainTextBlockSize = 1
			paddingHeaderSize = 0
			paddingSize = 0
			maxBodySize = int(ch.sendBufferSize) - plainHeaderSize - sequenceHeaderSize - paddingHeaderSize - signatureSize
			if bodyCount < maxBodySize {
				bodySize = bodyCount
			} else {
				bodySize = maxBodySize
			}
			chunkSize = plainHeaderSize + sequenceHeaderSize + bodySize + paddingSize + paddingHeaderSize + signatureSize
		}

		var stream = ua.NewWriter(sendBuffer)
		var encoder = ua.NewBinaryEncoder(stream, ch)

		// header
		ch.tokenLock.RLock()
		channelID := ch.channelID
		ch.tokenLock.RUnlock()
		encoder.WriteUInt32(ua.MessageTypeOpenFinal)
		encoder.WriteUInt32(uint32(chunkSize))
		encoder.WriteUInt32(channelID)

		// asymmetric security header
		encoder.WriteString(ch.securityPolicyURI)
		switch ch.securityMode {
		case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
			encoder.WriteByteArray(ch.localCertificate)
			encoder.WriteByteArray(ch.remoteThumbprint[:])
		default:
			encoder.WriteByteArray(nil)
			encoder.WriteByteArray(nil)
		}

		if plainHeaderSize != int(stream.Len()) {
			return ua.BadEncodingError
		}

		// sequence header
		encoder.WriteUInt32(ch.getNextSequenceNumber())
		encoder.WriteUInt32(request.RequestHandle)

		// body
		_, err := io.CopyN(stream, bodyStream, int64(bodySize))
		if err != nil {
			return err
		}
		bodyCount -= bodySize

		// padding
		switch ch.securityMode {
		case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
			paddingByte := byte(paddingSize & 0xFF)
			encoder.WriteByte(paddingByte)
			for i := int(0); i < paddingSize; i++ {
				encoder.WriteByte(paddingByte)
			}

			if paddingHeaderSize == 2 {
				extraPaddingByte := byte((paddingSize >> 8) & 0xFF)
				encoder.WriteByte(extraPaddingByte)
			}
		}

		if bodyCount > 0 {
			return ua.BadEncodingError
		}

		// sign
		switch ch.securityMode {
		case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
			signature, err := ch.securityPolicy.RSASign(ch.localPrivateKey, stream.Bytes())
			if err != nil {
				return err
			}
			if len(signature) != signatureSize {
				return ua.BadEncodingError
			}
			_, err = stream.Write(signature)
			if err != nil {
				return err
			}
		}

		// encrypt
		switch ch.securityMode {
		case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
			var encryptionBuffer = *(ch.bytesPool.Get().(*[]byte))
			defer ch.bytesPool.Put(&encryptionBuffer)

			position := int(stream.Len())
			copy(encryptionBuffer, stream.Bytes()[:plainHeaderSize])
			plainText := make([]byte, plainTextBlockSize)
			jj := plainHeaderSize
			for ii := plainHeaderSize; ii < position; ii += plainTextBlockSize {
				copy(plainText, stream.Bytes()[ii:])
				// encrypt with remote public key.
				cipherText, err := ch.securityPolicy.RSAEncrypt(ch.remotePublicKey, plainText)
				if err != nil {
					return err
				}
				if len(cipherText) != cipherTextBlockSize {
					return ua.BadEncodingError
				}
				copy(encryptionBuffer[jj:], cipherText)
				jj += cipherTextBlockSize
			}
			if jj != chunkSize {
				return ua.BadEncodingError
			}
			// pass buffer to transport
			_, err := ch.Write(encryptionBuffer[:chunkSize])
			if err != nil {
				return err
			}

		default:

			if stream.Len() != chunkSize {
				return ua.BadEncodingError
			}
			// pass buffer to transport
			_, err := ch.Write(stream.Bytes())
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// sendCloseSecureChannelRequest sends the close secure channel request on transport channel.
func (ch *clientSecureChannel) sendCloseSecureChannelRequest(ctx context.Context, request ua.ServiceRequest) error {
	var bodyStream = buffer.NewPartitionAt(ch.bufferPool)
	defer bodyStream.Reset()

	var sendBuffer = *(ch.bytesPool.Get().(*[]byte))
	defer ch.bytesPool.Put(&sendBuffer)

	var bodyEncoder = ua.NewBinaryEncoder(bodyStream, ch)

	switch req := request.(type) {
	case *ua.CloseSecureChannelRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCloseSecureChannelRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	default:
		return ua.BadEncodingError
	}

	if i := int64(ch.maxRequestMessageSize); i > 0 && bodyStream.Len() > i {
		return ua.BadRequestTooLarge
	}

	var chunkCount int
	var bodyCount = int(bodyStream.Len())
	var signatureSize = ch.securityPolicy.SymSignatureSize()
	var encryptionBlockSize = ch.securityPolicy.SymEncryptionBlockSize()

	for bodyCount > 0 {
		chunkCount++
		if i := int(ch.maxRequestChunkCount); i > 0 && chunkCount > i {
			return ua.BadRequestTooLarge
		}

		// plan
		var plainHeaderSize int
		var paddingHeaderSize int
		var maxBodySize int
		var bodySize int
		var paddingSize int
		var chunkSize int
		switch ch.securityMode {
		case ua.MessageSecurityModeSignAndEncrypt:
			plainHeaderSize = 16
			if encryptionBlockSize > 256 {
				paddingHeaderSize = 2
			} else {
				paddingHeaderSize = 1
			}
			maxBodySize = (((int(ch.sendBufferSize) - plainHeaderSize) / encryptionBlockSize) * encryptionBlockSize) - sequenceHeaderSize - paddingHeaderSize - signatureSize
			if bodyCount < maxBodySize {
				bodySize = bodyCount
				paddingSize = (encryptionBlockSize - ((sequenceHeaderSize + bodySize + paddingHeaderSize + signatureSize) % encryptionBlockSize)) % encryptionBlockSize
			} else {
				bodySize = maxBodySize
				paddingSize = 0
			}
			chunkSize = plainHeaderSize + sequenceHeaderSize + bodySize + paddingSize + paddingHeaderSize + signatureSize

		default:
			plainHeaderSize = 16
			paddingHeaderSize = 0
			paddingSize = 0
			maxBodySize = int(ch.sendBufferSize) - plainHeaderSize - sequenceHeaderSize - paddingHeaderSize - signatureSize
			if bodyCount < maxBodySize {
				bodySize = bodyCount
			} else {
				bodySize = maxBodySize
			}
			chunkSize = plainHeaderSize + sequenceHeaderSize + bodySize + paddingSize + paddingHeaderSize + signatureSize
		}

		var stream = ua.NewWriter(sendBuffer)
		var encoder = ua.NewBinaryEncoder(stream, ch)

		// header
		if bodyCount > bodySize {
			return ua.BadEncodingError
		} else {
			encoder.WriteUInt32(ua.MessageTypeCloseFinal)
		}
		encoder.WriteUInt32(uint32(chunkSize))

		// snapshot channelID/tokenID and update sending keys safely under tokenLock
		channelID, tokenID, err := ch.ensureSendingKeys()
		if err != nil {
			return err
		}

		encoder.WriteUInt32(channelID)

		// symmetric security header
		encoder.WriteUInt32(tokenID)

		// sequence header
		encoder.WriteUInt32(ch.getNextSequenceNumber())
		encoder.WriteUInt32(request.Header().RequestHandle)

		// body
		_, err = io.CopyN(stream, bodyStream, int64(bodySize))
		if err != nil {
			return err
		}
		bodyCount -= bodySize

		// padding
		if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
			paddingByte := byte(paddingSize & 0xFF)
			encoder.WriteByte(paddingByte)
			for i := 0; i < paddingSize; i++ {
				encoder.WriteByte(paddingByte)
			}

			if paddingHeaderSize == 2 {
				extraPaddingByte := byte((paddingSize >> 8) & 0xFF)
				encoder.WriteByte(extraPaddingByte)
			}
		}

		// sign
		switch ch.securityMode {
		case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
			ch.symSignHMAC.Reset()
			_, err := ch.symSignHMAC.Write(stream.Bytes())
			if err != nil {
				return err
			}
			signature := ch.symSignHMAC.Sum(nil)
			stream.Write(signature)
		}

		// encrypt
		if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
			span := stream.Bytes()[plainHeaderSize:]
			if len(span)%ch.symEncryptingBlockCipher.BlockSize() != 0 {
				return ua.BadEncodingError
			}
			cipher.NewCBCEncrypter(ch.symEncryptingBlockCipher, ch.localInitializationVector).CryptBlocks(span, span)
		}

		// pass buffer to transport
		_, err = ch.Write(stream.Bytes())
		if err != nil {
			return err
		}
	}
	return nil
}

// sendServiceRequest sends the service request on transport channel.
func (ch *clientSecureChannel) sendServiceRequest(ctx context.Context, request ua.ServiceRequest) error {
	var bodyStream = buffer.NewPartitionAt(ch.bufferPool)
	defer bodyStream.Reset()

	var sendBuffer = *(ch.bytesPool.Get().(*[]byte))
	defer ch.bytesPool.Put(&sendBuffer)

	var bodyEncoder = ua.NewBinaryEncoder(bodyStream, ch)

	switch req := request.(type) {

	// frequent
	case *ua.PublishRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDPublishRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.ReadRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDReadRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.BrowseRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDBrowseRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.BrowseNextRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDBrowseNextRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.TranslateBrowsePathsToNodeIDsRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDTranslateBrowsePathsToNodeIDsRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.WriteRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDWriteRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CallRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCallRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.HistoryReadRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDHistoryReadRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}

	// moderate
	case *ua.GetEndpointsRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDGetEndpointsRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.OpenSecureChannelRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDOpenSecureChannelRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CloseSecureChannelRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCloseSecureChannelRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CreateSessionRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCreateSessionRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.ActivateSessionRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDActivateSessionRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CloseSessionRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCloseSessionRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CreateMonitoredItemsRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCreateMonitoredItemsRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.DeleteMonitoredItemsRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDDeleteMonitoredItemsRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CreateSubscriptionRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCreateSubscriptionRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.DeleteSubscriptionsRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDDeleteSubscriptionsRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.SetPublishingModeRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDSetPublishingModeRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}

		// rare
	case *ua.ModifyMonitoredItemsRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDModifyMonitoredItemsRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.SetMonitoringModeRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDSetMonitoringModeRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.SetTriggeringRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDSetTriggeringRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.ModifySubscriptionRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDModifySubscriptionRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.RepublishRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDRepublishRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.TransferSubscriptionsRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDTransferSubscriptionsRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.FindServersRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDFindServersRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.FindServersOnNetworkRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDFindServersOnNetworkRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.RegisterServerRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDRegisterServerRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.RegisterServer2Request:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDRegisterServer2RequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CancelRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCancelRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.AddNodesRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDAddNodesRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.AddReferencesRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDAddReferencesRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.DeleteNodesRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDDeleteNodesRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.DeleteReferencesRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDDeleteReferencesRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.RegisterNodesRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDRegisterNodesRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.UnregisterNodesRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDUnregisterNodesRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.QueryFirstRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDQueryFirstRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.QueryNextRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDQueryNextRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	case *ua.HistoryUpdateRequest:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDHistoryUpdateRequestEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(req); err != nil {
			return ua.BadEncodingError
		}
	default:
		return ua.BadEncodingError
	}

	if i := int64(ch.maxRequestMessageSize); i > 0 && bodyStream.Len() > i {
		return ua.BadRequestTooLarge
	}

	var chunkCount int
	var bodyCount = int(bodyStream.Len())
	var signatureSize = ch.securityPolicy.SymSignatureSize()
	var encryptionBlockSize = ch.securityPolicy.SymEncryptionBlockSize()

	for bodyCount > 0 {
		chunkCount++
		if i := int(ch.maxRequestChunkCount); i > 0 && chunkCount > i {
			return ua.BadRequestTooLarge
		}

		// plan
		var plainHeaderSize int
		var paddingHeaderSize int
		var maxBodySize int
		var bodySize int
		var paddingSize int
		var chunkSize int
		switch ch.securityMode {
		case ua.MessageSecurityModeSignAndEncrypt:
			plainHeaderSize = 16
			if encryptionBlockSize > 256 {
				paddingHeaderSize = 2
			} else {
				paddingHeaderSize = 1
			}
			maxBodySize = (((int(ch.sendBufferSize) - plainHeaderSize) / encryptionBlockSize) * encryptionBlockSize) - sequenceHeaderSize - paddingHeaderSize - signatureSize
			if bodyCount < maxBodySize {
				bodySize = bodyCount
				paddingSize = (encryptionBlockSize - ((sequenceHeaderSize + bodySize + paddingHeaderSize + signatureSize) % encryptionBlockSize)) % encryptionBlockSize
			} else {
				bodySize = maxBodySize
				paddingSize = 0
			}
			chunkSize = plainHeaderSize + sequenceHeaderSize + bodySize + paddingSize + paddingHeaderSize + signatureSize

		default:
			plainHeaderSize = 16
			paddingHeaderSize = 0
			paddingSize = 0
			maxBodySize = int(ch.sendBufferSize) - plainHeaderSize - sequenceHeaderSize - paddingHeaderSize - signatureSize
			if bodyCount < maxBodySize {
				bodySize = bodyCount
			} else {
				bodySize = maxBodySize
			}
			chunkSize = plainHeaderSize + sequenceHeaderSize + bodySize + paddingSize + paddingHeaderSize + signatureSize
		}

		var stream = ua.NewWriter(sendBuffer)
		var encoder = ua.NewBinaryEncoder(stream, ch)

		// header
		if bodyCount > bodySize {
			encoder.WriteUInt32(ua.MessageTypeChunk)
		} else {
			encoder.WriteUInt32(ua.MessageTypeFinal)
		}
		encoder.WriteUInt32(uint32(chunkSize))

		// snapshot channelID/tokenID and update sending keys safely under tokenLock
		channelID, tokenID, err := ch.ensureSendingKeys()
		if err != nil {
			return err
		}

		encoder.WriteUInt32(channelID)

		// symmetric security header
		encoder.WriteUInt32(tokenID)

		// sequence header
		encoder.WriteUInt32(ch.getNextSequenceNumber())
		encoder.WriteUInt32(request.Header().RequestHandle)

		// body
		_, err = io.CopyN(stream, bodyStream, int64(bodySize))
		if err != nil {
			return err
		}
		bodyCount -= bodySize

		// padding
		if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
			paddingByte := byte(paddingSize & 0xFF)
			encoder.WriteByte(paddingByte)
			for i := 0; i < paddingSize; i++ {
				encoder.WriteByte(paddingByte)
			}

			if paddingHeaderSize == 2 {
				extraPaddingByte := byte((paddingSize >> 8) & 0xFF)
				encoder.WriteByte(extraPaddingByte)
			}
		}

		// sign
		switch ch.securityMode {
		case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
			ch.symSignHMAC.Reset()
			_, err := ch.symSignHMAC.Write(stream.Bytes())
			if err != nil {
				return err
			}
			signature := ch.symSignHMAC.Sum(nil)
			stream.Write(signature)
		}

		// encrypt
		if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
			span := stream.Bytes()[plainHeaderSize:]
			if len(span)%ch.symEncryptingBlockCipher.BlockSize() != 0 {
				return ua.BadEncodingError
			}
			cipher.NewCBCEncrypter(ch.symEncryptingBlockCipher, ch.localInitializationVector).CryptBlocks(span, span)
		}

		// pass buffer to transport
		_, err = ch.Write(stream.Bytes())
		if err != nil {
			return err
		}
	}
	return nil
}

// ensureSendingKeys updates symmetric sending keys when tokenID advances.
// Callers must hold ch.sendingSemaphore.
func (ch *clientSecureChannel) ensureSendingKeys() (uint32, uint32, error) {
	ch.tokenLock.RLock()
	channelID := ch.channelID
	tokenID := ch.tokenID
	needsUpdate := tokenID != ch.sendingTokenID
	ch.tokenLock.RUnlock()
	if !needsUpdate {
		return channelID, tokenID, nil
	}

	ch.tokenLock.Lock()
	defer ch.tokenLock.Unlock()
	channelID = ch.channelID
	tokenID = ch.tokenID
	if tokenID != ch.sendingTokenID {
		switch ch.securityMode {
		case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
			localSecurityKey := calculatePSHA(ch.remoteNonce, ch.localNonce, len(ch.localSigningKey)+len(ch.localEncryptingKey)+len(ch.localInitializationVector), ch.securityPolicyURI)
			jj := copy(ch.localSigningKey, localSecurityKey)
			jj += copy(ch.localEncryptingKey, localSecurityKey[jj:])
			copy(ch.localInitializationVector, localSecurityKey[jj:])

			ch.symSignHMAC = ch.securityPolicy.SymHMACFactory(ch.localSigningKey)
			if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
				c, err := aes.NewCipher(ch.localEncryptingKey)
				if err != nil {
					return 0, 0, ua.BadSecurityChecksFailed
				}
				ch.symEncryptingBlockCipher = c
			}
		}
		ch.sendingTokenID = tokenID
	}
	return channelID, tokenID, nil
}

// responseWorker starts a task to receive service responses from transport channel.
func (ch *clientSecureChannel) responseWorker() {
	for {
		res, status := ch.readResponse()
		if status != ua.Good {
			if ch.closing.Load() {
				ch.statusCode = ua.Good
			} else {
				ch.statusCode = status
			}
			ch.pendingMu.Lock()
			for k := range ch.pendingResponses {
				delete(ch.pendingResponses, k)
			}
			ch.pendingMu.Unlock()
			close(ch.closed)
			return
		}
		ch.handleResponse(res)
	}
}

// readResponse receives next service response from transport channel.
func (ch *clientSecureChannel) readResponse() (ua.ServiceResponse, ua.StatusCode) {
	ch.receivingSemaphore.Lock()
	defer ch.receivingSemaphore.Unlock()
	var res ua.ServiceResponse
	var paddingHeaderSize int
	var plainHeaderSize int
	var bodySize int
	var paddingSize int
	signatureSize := ch.securityPolicy.SymSignatureSize()

	var bodyStream = buffer.NewPartitionAt(ch.bufferPool)
	defer bodyStream.Reset()

	var receiveBuffer = *(ch.bytesPool.Get().(*[]byte))
	defer ch.bytesPool.Put(&receiveBuffer)

	var bodyDecoder = ua.NewBinaryDecoder(bodyStream, ch)

	// read chunks
	var chunkCount int
	var isFinal bool

	for !isFinal {
		chunkCount++
		if i := int(ch.maxResponseChunkCount); i > 0 && chunkCount > i {
			return nil, ua.BadResponseTooLarge
		}

		count, err := ch.Read(receiveBuffer)
		if err != nil {
			if status, ok := err.(ua.StatusCode); ok {
				return nil, status
			}
			return nil, ua.BadSecureChannelClosed
		}
		if count < 8 {
			return nil, ua.BadDecodingError
		}

		var stream = bytes.NewReader(receiveBuffer[0:count])
		var decoder = ua.NewBinaryDecoder(stream, ch)

		var messageType uint32
		if err := decoder.ReadUInt32(&messageType); err != nil {
			return nil, ua.BadDecodingError
		}
		var messageLength uint32
		if err := decoder.ReadUInt32(&messageLength); err != nil {
			return nil, ua.BadDecodingError
		}

		if count != int(messageLength) {
			return nil, ua.BadDecodingError
		}

		switch messageType {
		case ua.MessageTypeChunk, ua.MessageTypeFinal:
			// header
			var channelID uint32
			if err := decoder.ReadUInt32(&channelID); err != nil {
				return nil, ua.BadDecodingError
			}
			ch.tokenLock.RLock()
			expectedChannelID := ch.channelID
			ch.tokenLock.RUnlock()
			if channelID != expectedChannelID {
				return nil, ua.BadTCPSecureChannelUnknown
			}

			// symmetric security header
			var tokenID uint32
			if err := decoder.ReadUInt32(&tokenID); err != nil {
				return nil, ua.BadDecodingError
			}
			if tokenID == 0 {
				return nil, ua.BadSecureChannelTokenUnknown
			}

			// Derive candidate receiving keys into locals and commit under write lock
			// ONLY after decryption and HMAC verification succeed.
			ch.tokenLock.RLock()
			curRecvTokenID := ch.receivingTokenID
			expectedTokenID := ch.tokenID
			localNonce := append([]byte(nil), ch.localNonce...)
			remoteNonce := append([]byte(nil), ch.remoteNonce...)
			useRemoteIV := ch.remoteInitializationVector
			useDecryptBlock := ch.symDecryptingBlockCipher
			useVerifyHMAC := ch.symVerifyHMAC
			ch.tokenLock.RUnlock()

			switchingToken := tokenID != curRecvTokenID
			var (
				nextRemoteSigningKey []byte
				nextRemoteEncKey     []byte
				nextRemoteIV         []byte
			)
			if switchingToken {
				if expectedTokenID != 0 && tokenID != expectedTokenID {
					return nil, ua.BadSecureChannelTokenUnknown
				}
				switch ch.securityMode {
				case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
					nextRemoteSigningKey = make([]byte, ch.securityPolicy.SymSignatureKeySize())
					nextRemoteEncKey = make([]byte, ch.securityPolicy.SymEncryptionKeySize())
					nextRemoteIV = make([]byte, ch.securityPolicy.SymEncryptionBlockSize())

					remoteSecurityKey := calculatePSHA(localNonce, remoteNonce, len(nextRemoteSigningKey)+len(nextRemoteEncKey)+len(nextRemoteIV), ch.securityPolicyURI)
					jj := copy(nextRemoteSigningKey, remoteSecurityKey)
					jj += copy(nextRemoteEncKey, remoteSecurityKey[jj:])
					copy(nextRemoteIV, remoteSecurityKey[jj:])

					useRemoteIV = nextRemoteIV
					useVerifyHMAC = ch.securityPolicy.SymHMACFactory(nextRemoteSigningKey)
					if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
						c, err := aes.NewCipher(nextRemoteEncKey)
						if err != nil {
							return nil, ua.BadSecurityChecksFailed
						}
						useDecryptBlock = c
					}
				}
			}

			plainHeaderSize = 16
			if count < plainHeaderSize+sequenceHeaderSize+signatureSize {
				return nil, ua.BadDecodingError
			}
			// decrypt
			if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
				if useDecryptBlock == nil {
					return nil, ua.BadSecurityChecksFailed
				}
				span := receiveBuffer[plainHeaderSize:count]
				if len(span)%useDecryptBlock.BlockSize() != 0 {
					return nil, ua.BadDecodingError
				}
				cipher.NewCBCDecrypter(useDecryptBlock, useRemoteIV).CryptBlocks(span, span)
			}

			// verify
			switch ch.securityMode {
			case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
				if useVerifyHMAC == nil {
					return nil, ua.BadSecurityChecksFailed
				}
				sigStart := count - signatureSize
				if sigStart < plainHeaderSize {
					return nil, ua.BadDecodingError
				}
				useVerifyHMAC.Reset()
				useVerifyHMAC.Write(receiveBuffer[:sigStart])
				sig := useVerifyHMAC.Sum(nil)
				if !hmac.Equal(sig, receiveBuffer[sigStart:count]) {
					return nil, ua.BadSecurityChecksFailed
				}
			}

			// Commit verified token and receiving keys under write lock.
			if switchingToken {
				ch.tokenLock.Lock()
				ch.receivingTokenID = tokenID
				if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
					ch.remoteSigningKey = nextRemoteSigningKey
					ch.remoteEncryptingKey = nextRemoteEncKey
					ch.remoteInitializationVector = nextRemoteIV
					ch.symVerifyHMAC = useVerifyHMAC
					if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
						ch.symDecryptingBlockCipher = useDecryptBlock
					}
				}
				ch.tokenLock.Unlock()
			}

			// read sequence header
			var unused uint32
			if err = decoder.ReadUInt32(&unused); err != nil {
				return nil, ua.BadDecodingError
			}

			if err = decoder.ReadUInt32(&unused); err != nil {
				return nil, ua.BadDecodingError
			}

			// body
			switch ch.securityMode {
			case ua.MessageSecurityModeSignAndEncrypt:
				if ch.securityPolicy.SymEncryptionBlockSize() > 256 {
					paddingHeaderSize = 2
				} else {
					paddingHeaderSize = 1
				}
				start := int(messageLength) - signatureSize - paddingHeaderSize
				if start < plainHeaderSize+sequenceHeaderSize || start+paddingHeaderSize > count {
					return nil, ua.BadDecodingError
				}
				if paddingHeaderSize == 2 {
					paddingSize = int(binary.LittleEndian.Uint16(receiveBuffer[start : start+2]))
				} else {
					paddingSize = int(receiveBuffer[start])
				}
				bodySize = int(messageLength) - plainHeaderSize - sequenceHeaderSize - paddingSize - paddingHeaderSize - signatureSize

			default:
				bodySize = int(messageLength) - plainHeaderSize - sequenceHeaderSize - signatureSize
			}

			m := plainHeaderSize + sequenceHeaderSize
			n := m + bodySize
			if bodySize < 0 || m < 0 || n < m || n > count {
				return nil, ua.BadDecodingError
			}
			_, err = bodyStream.Write(receiveBuffer[m:n])
			if err != nil {
				return nil, ua.BadTCPInternalError
			}

			isFinal = messageType == ua.MessageTypeFinal

		case ua.MessageTypeOpenFinal:
			// header
			var unused1 uint32
			if err = decoder.ReadUInt32(&unused1); err != nil {
				return nil, ua.BadDecodingError
			}
			// asymmetric header
			var unused2 string
			if err = decoder.ReadString(&unused2); err != nil {
				return nil, ua.BadDecodingError
			}
			var unused3 ua.ByteString
			if err := decoder.ReadByteString(&unused3); err != nil {
				return nil, ua.BadDecodingError
			}
			if err := decoder.ReadByteString(&unused3); err != nil {
				return nil, ua.BadDecodingError
			}
			plainHeaderSize = count - stream.Len()

			// decrypt
			switch ch.securityMode {
			case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
				cipherTextBlockSize := ch.localPrivateKeySize
				if cipherTextBlockSize <= 0 || int(messageLength) < plainHeaderSize || (int(messageLength)-plainHeaderSize)%cipherTextBlockSize != 0 {
					return nil, ua.BadDecodingError
				}
				cipherText := make([]byte, cipherTextBlockSize)
				jj := plainHeaderSize
				for ii := plainHeaderSize; ii < int(messageLength); ii += cipherTextBlockSize {
					copy(cipherText, receiveBuffer[ii:ii+cipherTextBlockSize])
					// decrypt with local private key.
					plainText, err := ch.securityPolicy.RSADecrypt(ch.localPrivateKey, cipherText)
					if err != nil {
						return nil, ua.BadDecodingError
					}
					jj += copy(receiveBuffer[jj:], plainText)
				}
				// msg is shorter after decryption
				messageLength = uint32(jj)
			}

			// verify
			switch ch.securityMode {
			case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
				// verify with remote public key.
				sigEnd := int(messageLength)
				sigStart := sigEnd - ch.remotePublicKeySize
				if sigStart < plainHeaderSize || sigEnd > len(receiveBuffer) {
					return nil, ua.BadDecodingError
				}
				err := ch.securityPolicy.RSAVerify(ch.remotePublicKey, receiveBuffer[:sigStart], receiveBuffer[sigStart:sigEnd])
				if err != nil {
					return nil, ua.BadDecodingError
				}
			}

			// sequence header
			var unused uint32
			if err = decoder.ReadUInt32(&unused); err != nil {
				return nil, ua.BadDecodingError
			}
			if err = decoder.ReadUInt32(&unused); err != nil {
				return nil, ua.BadDecodingError
			}

			// body
			switch ch.securityMode {
			case ua.MessageSecurityModeSignAndEncrypt, ua.MessageSecurityModeSign:
				cipherTextBlockSize := ch.localPrivateKeySize
				signatureSize := ch.remotePublicKeySize
				if cipherTextBlockSize > 256 {
					paddingHeaderSize = 2
				} else {
					paddingHeaderSize = 1
				}
				start := int(messageLength) - signatureSize - paddingHeaderSize
				if start < plainHeaderSize+sequenceHeaderSize || start+paddingHeaderSize > int(messageLength) {
					return nil, ua.BadDecodingError
				}
				if paddingHeaderSize == 2 {
					paddingSize = int(binary.LittleEndian.Uint16(receiveBuffer[start : start+2]))
				} else {
					paddingSize = int(receiveBuffer[start])
				}
				bodySize = int(messageLength) - plainHeaderSize - sequenceHeaderSize - paddingSize - paddingHeaderSize - signatureSize

			default:
				bodySize = int(messageLength) - plainHeaderSize - sequenceHeaderSize // - ch.asymRemoteSignatureSize
			}

			m := plainHeaderSize + sequenceHeaderSize
			n := m + bodySize
			if bodySize < 0 || m < 0 || n < m || n > int(messageLength) {
				return nil, ua.BadDecodingError
			}
			if _, err := bodyStream.Write(receiveBuffer[m:n]); err != nil {
				return nil, ua.BadTCPInternalError
			}

			isFinal = messageType == ua.MessageTypeOpenFinal

		case ua.MessageTypeError, ua.MessageTypeAbort:
			var statusCode uint32
			if err := decoder.ReadUInt32(&statusCode); err != nil {
				return nil, ua.BadDecodingError
			}
			var unused string
			if err = decoder.ReadString(&unused); err != nil {
				return nil, ua.BadDecodingError
			}
			return nil, ua.StatusCode(statusCode)

		default:
			return nil, ua.BadUnknownResponse
		}

		if i := int64(ch.maxResponseMessageSize); i > 0 && bodyStream.Len() > i {
			return nil, ua.BadResponseTooLarge
		}
	}

	var nodeID ua.NodeID
	if err := bodyDecoder.ReadNodeID(&nodeID); err != nil {
		return nil, ua.BadDecodingError
	}
	var temp any
	switch nodeID {

	// frequent
	case ua.ObjectIDPublishResponseEncodingDefaultBinary:
		temp = new(ua.PublishResponse)
	case ua.ObjectIDReadResponseEncodingDefaultBinary:
		temp = new(ua.ReadResponse)
	case ua.ObjectIDBrowseResponseEncodingDefaultBinary:
		temp = new(ua.BrowseResponse)
	case ua.ObjectIDBrowseNextResponseEncodingDefaultBinary:
		temp = new(ua.BrowseNextResponse)
	case ua.ObjectIDTranslateBrowsePathsToNodeIDsResponseEncodingDefaultBinary:
		temp = new(ua.TranslateBrowsePathsToNodeIDsResponse)
	case ua.ObjectIDWriteResponseEncodingDefaultBinary:
		temp = new(ua.WriteResponse)
	case ua.ObjectIDCallResponseEncodingDefaultBinary:
		temp = new(ua.CallResponse)
	case ua.ObjectIDHistoryReadResponseEncodingDefaultBinary:
		temp = new(ua.HistoryReadResponse)

	// moderate
	case ua.ObjectIDGetEndpointsResponseEncodingDefaultBinary:
		temp = new(ua.GetEndpointsResponse)
	case ua.ObjectIDOpenSecureChannelResponseEncodingDefaultBinary:
		temp = new(ua.OpenSecureChannelResponse)
	case ua.ObjectIDCloseSecureChannelResponseEncodingDefaultBinary:
		temp = new(ua.CloseSecureChannelResponse)
	case ua.ObjectIDCreateSessionResponseEncodingDefaultBinary:
		temp = new(ua.CreateSessionResponse)
	case ua.ObjectIDActivateSessionResponseEncodingDefaultBinary:
		temp = new(ua.ActivateSessionResponse)
	case ua.ObjectIDCloseSessionResponseEncodingDefaultBinary:
		temp = new(ua.CloseSessionResponse)
	case ua.ObjectIDCreateMonitoredItemsResponseEncodingDefaultBinary:
		temp = new(ua.CreateMonitoredItemsResponse)
	case ua.ObjectIDDeleteMonitoredItemsResponseEncodingDefaultBinary:
		temp = new(ua.DeleteMonitoredItemsResponse)
	case ua.ObjectIDCreateSubscriptionResponseEncodingDefaultBinary:
		temp = new(ua.CreateSubscriptionResponse)
	case ua.ObjectIDDeleteSubscriptionsResponseEncodingDefaultBinary:
		temp = new(ua.DeleteSubscriptionsResponse)
	case ua.ObjectIDSetPublishingModeResponseEncodingDefaultBinary:
		temp = new(ua.SetPublishingModeResponse)
	case ua.ObjectIDServiceFaultEncodingDefaultBinary:
		temp = new(ua.ServiceFault)

		// rare
	case ua.ObjectIDModifyMonitoredItemsResponseEncodingDefaultBinary:
		temp = new(ua.ModifyMonitoredItemsResponse)
	case ua.ObjectIDSetMonitoringModeResponseEncodingDefaultBinary:
		temp = new(ua.SetMonitoringModeResponse)
	case ua.ObjectIDSetTriggeringResponseEncodingDefaultBinary:
		temp = new(ua.SetTriggeringResponse)
	case ua.ObjectIDModifySubscriptionResponseEncodingDefaultBinary:
		temp = new(ua.ModifySubscriptionResponse)
	case ua.ObjectIDRepublishResponseEncodingDefaultBinary:
		temp = new(ua.RepublishResponse)
	case ua.ObjectIDTransferSubscriptionsResponseEncodingDefaultBinary:
		temp = new(ua.TransferSubscriptionsResponse)
	case ua.ObjectIDFindServersResponseEncodingDefaultBinary:
		temp = new(ua.FindServersResponse)
	case ua.ObjectIDFindServersOnNetworkResponseEncodingDefaultBinary:
		temp = new(ua.FindServersOnNetworkResponse)
	case ua.ObjectIDRegisterServerResponseEncodingDefaultBinary:
		temp = new(ua.RegisterServerResponse)
	case ua.ObjectIDRegisterServer2ResponseEncodingDefaultBinary:
		temp = new(ua.RegisterServer2Response)
	case ua.ObjectIDCancelResponseEncodingDefaultBinary:
		temp = new(ua.CancelResponse)
	case ua.ObjectIDAddNodesResponseEncodingDefaultBinary:
		temp = new(ua.AddNodesResponse)
	case ua.ObjectIDAddReferencesResponseEncodingDefaultBinary:
		temp = new(ua.AddReferencesResponse)
	case ua.ObjectIDDeleteNodesResponseEncodingDefaultBinary:
		temp = new(ua.DeleteNodesResponse)
	case ua.ObjectIDDeleteReferencesResponseEncodingDefaultBinary:
		temp = new(ua.DeleteReferencesResponse)
	case ua.ObjectIDRegisterNodesResponseEncodingDefaultBinary:
		temp = new(ua.RegisterNodesResponse)
	case ua.ObjectIDUnregisterNodesResponseEncodingDefaultBinary:
		temp = new(ua.UnregisterNodesResponse)
	case ua.ObjectIDQueryFirstResponseEncodingDefaultBinary:
		temp = new(ua.QueryFirstResponse)
	case ua.ObjectIDQueryNextResponseEncodingDefaultBinary:
		temp = new(ua.QueryNextResponse)
	case ua.ObjectIDHistoryUpdateResponseEncodingDefaultBinary:
		temp = new(ua.HistoryUpdateResponse)
	default:
		return nil, ua.BadDecodingError
	}

	// decode fields from message stream
	if err := bodyDecoder.Decode(temp); err != nil {
		return nil, ua.BadDecodingError
	}
	res, ok := temp.(ua.ServiceResponse)
	if !ok {
		return nil, ua.BadDecodingError
	}

	if ch.trace {
		b, _ := json.MarshalIndent(res, "", " ")
		log.Printf("%s%s", reflect.TypeOf(res).Elem().Name(), b)
	}

	return res, ua.Good
}

// handleResponse directs the response to the correct handler.
func (ch *clientSecureChannel) handleResponse(res ua.ServiceResponse) error {
	hnd := res.Header().RequestHandle
	ch.pendingMu.Lock()
	op, ok := ch.pendingResponses[hnd]
	if ok {
		delete(ch.pendingResponses, hnd)
	}
	ch.pendingMu.Unlock()
	if ok {
		select {
		case op.ResponseCh() <- res:
		default:
			fmt.Println("In handleResponse, responseCh was blocked.")
		}
		return nil
	}
	return ua.BadUnknownResponse
}

// renewToken sends request to renew security token.
func (ch *clientSecureChannel) renewToken(ctx context.Context) error {
	request := &ua.OpenSecureChannelRequest{
		ClientProtocolVersion: protocolVersion,
		RequestType:           ua.SecurityTokenRequestTypeRenew,
		SecurityMode:          ch.securityMode,
		ClientNonce:           ua.ByteString(getNextNonce(ch.securityPolicy.NonceSize())),
		RequestedLifetime:     ch.tokenRequestedLifetime,
	}
	res, err := ch.Request(ctx, request)
	if err != nil {
		return err
	}
	response, ok := res.(*ua.OpenSecureChannelResponse)
	if !ok {
		return ua.BadUnknownResponse
	}
	if response.ServerProtocolVersion < protocolVersion {
		return ua.BadProtocolVersionUnsupported
	}

	ch.tokenLock.Lock()
	ch.tokenRenewalTime = time.Now().Add(time.Duration(response.SecurityToken.RevisedLifetime*75/100) * time.Millisecond)
	// ch.channelId = response.ua.SecurityToken.ChannelID
	ch.tokenID = response.SecurityToken.TokenID
	ch.localNonce = []byte(request.ClientNonce)
	ch.remoteNonce = []byte(response.ServerNonce)
	ch.tokenLock.Unlock()
	return nil
}

// calculatePSHA calculates the pseudo random function.
func calculatePSHA(secret, seed []byte, sizeBytes int, securityPolicyURI string) []byte {
	var mac hash.Hash
	switch securityPolicyURI {
	case ua.SecurityPolicyURIBasic128Rsa15, ua.SecurityPolicyURIBasic256:
		mac = hmac.New(sha1.New, secret)
	default:
		mac = hmac.New(sha256.New, secret)
	}
	size := mac.Size()
	output := make([]byte, sizeBytes)
	a := seed
	iterations := (sizeBytes + size - 1) / size
	for i := 0; i < iterations; i++ {
		mac.Reset()
		mac.Write(a)
		buf := mac.Sum(nil)
		a = buf
		mac.Reset()
		mac.Write(a)
		mac.Write(seed)
		buf2 := mac.Sum(nil)
		m := size * i
		n := sizeBytes - m
		if n > size {
			n = size
		}
		copy(output[m:m+n], buf2)
	}
	return output
}

// getNextRequestHandle gets next RequestHandle in sequence, skipping zero.
func (ch *clientSecureChannel) getNextRequestHandle() uint32 {
	for {
		old := atomic.LoadUint32(&ch.requestHandle)
		new := old
		if new == math.MaxUint32 {
			new = 0
		}
		new++
		if atomic.CompareAndSwapUint32(&ch.requestHandle, old, new) {
			return new
		}
	}
}

// getNextSequenceNumber gets next SequenceNumber in sequence, skipping zero.
func (ch *clientSecureChannel) getNextSequenceNumber() uint32 {
	for {
		old := atomic.LoadUint32(&ch.sequenceNumber)
		new := old
		if new == math.MaxUint32 {
			new = 0
		}
		new++
		if atomic.CompareAndSwapUint32(&ch.sequenceNumber, old, new) {
			return new
		}
	}
}

// getNextNonce gets next random nonce of requested length.
func getNextNonce(length int) []byte {
	var nonce = make([]byte, length)
	rand.Read(nonce)
	return nonce
}

func (ch *clientSecureChannel) writeTimeout() time.Duration {
	if ch.timeoutHint > 0 {
		return time.Duration(ch.timeoutHint) * time.Millisecond
	}
	return defaultClientWriteTimeout
}

func (ch *clientSecureChannel) readTimeout() time.Duration {
	ch.tokenLock.RLock()
	hasToken := ch.tokenID != 0
	ch.tokenLock.RUnlock()
	if !hasToken {
		if ch.connectTimeout > 0 {
			return time.Duration(ch.connectTimeout) * time.Millisecond
		}
		return time.Duration(defaultConnectTimeout) * time.Millisecond
	}
	if ch.tokenRequestedLifetime > 0 {
		return time.Duration(ch.tokenRequestedLifetime) * time.Millisecond
	}
	return time.Duration(defaultTokenRequestedLifetime) * time.Millisecond
}

// Write sends a chunk to the remote endpoint.
func (ch *clientSecureChannel) Write(p []byte) (int, error) {
	if ch.conn == nil {
		return 0, ua.BadSecureChannelClosed
	}
	_ = ch.conn.SetWriteDeadline(time.Now().Add(ch.writeTimeout()))
	n, err := ch.conn.Write(p)
	_ = ch.conn.SetWriteDeadline(time.Time{})
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

// Read receives a chunk from the remote endpoint.
func (ch *clientSecureChannel) Read(p []byte) (int, error) {
	if ch.conn == nil {
		return 0, ua.BadSecureChannelClosed
	}
	if len(p) < 8 {
		return 0, ua.BadDecodingError
	}
	_ = ch.conn.SetReadDeadline(time.Now().Add(ch.readTimeout()))
	defer func() { _ = ch.conn.SetReadDeadline(time.Time{}) }()

	num := 0
	count := 8
	headerEOF := false
	for num < count {
		n, err := ch.conn.Read(p[num:count])
		num += n
		if err != nil {
			if num == count && err == io.EOF {
				headerEOF = true
				break
			}
			return num, err
		}
		if n == 0 {
			return num, io.ErrUnexpectedEOF
		}
	}

	rawCount := binary.LittleEndian.Uint32(p[4:8])
	if rawCount < 8 || uint64(rawCount) > uint64(len(p)) {
		return num, ua.BadDecodingError
	}
	count = int(rawCount)
	if headerEOF {
		if count > num {
			return num, io.EOF
		}
		return num, nil
	}

	for num < count {
		n, err := ch.conn.Read(p[num:count])
		num += n
		if err != nil {
			if num == count && err == io.EOF {
				return num, nil
			}
			return num, err
		}
		if n == 0 {
			return num, io.ErrUnexpectedEOF
		}
	}

	return num, nil
}
