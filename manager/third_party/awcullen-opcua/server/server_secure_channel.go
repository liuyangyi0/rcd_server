package server

import (
	"bytes"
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
	"hash"
	"io"
	"log"
	"math"
	"net"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/awcullen/opcua/ua"
	"github.com/djherbis/buffer"
)

const (
	// documents the version of binary protocol that this library supports.
	protocolVersion uint32 = 0
	// defaultMaxBufferSize is the default limit on the size of the send and receive buffers.
	defaultMaxBufferSize uint32 = 64 * 1024
	// defaultMaxMessageSize is the default limit on the size of messages that may be accepted.
	defaultMaxMessageSize uint32 = 64 * 1024 * 1024
	// defaultMaxChunkCount is the default limit on the number of message chunks that may be accepted.
	defaultMaxChunkCount uint32 = 4 * 1024
	// sequenceHeaderSize is the size of the sequence header
	sequenceHeaderSize int = 8
	// the minimum number of milliseconds that a Token may be used before being renewed by the client. (5 min)
	minTokenLifetime uint32 = 300 * 1000
	// the maximum number of milliseconds that a Token may be used before being renewed by the client. (60 min)
	maxTokenLifetime uint32 = 3600 * 1000
	// defaultWriteTimeout bounds socket writes so a blackholed peer cannot stall shutdown or publishing.
	defaultWriteTimeout = 10 * time.Second
	// minRSAModulusBytes enforces a minimum 1024-bit RSA key size (required for safe OAEP/PSS padding).
	minRSAModulusBytes = 128
	// OPC UA Part 6 §6.7.2.4 sequence number wraparound bounds.
	sequenceWrapThreshold uint32 = math.MaxUint32 - 1024
	sequenceWrapTargetMax uint32 = 1024
)

// serverSecureChannel implements a secure channel for binary data over Tcp.
type serverSecureChannel struct {
	sync.RWMutex
	srv                         *Server
	localCertificate            []byte
	remoteCertificate           []byte
	localPrivateKey             *rsa.PrivateKey
	remotePublicKey             *rsa.PublicKey
	remoteApplicationURI        string
	localNonce                  []byte
	remoteNonce                 []byte
	channelID                   uint32
	lastTokenID                 uint32
	securityPolicyURI           string
	securityPolicy              ua.SecurityPolicy
	securityMode                ua.MessageSecurityMode
	remoteCertificateThumbprint []byte
	localEndpoint               ua.EndpointDescription
	discoveryOnly               bool
	sendingSemaphore            sync.Mutex
	receivingSemaphore          sync.Mutex
	lastSequenceNumber          uint32
	hasRemoteSequenceNumber     bool
	remoteSequenceNumber        uint32
	pendingTokenID              uint32
	pendingTokenExpiration      time.Time
	tokenID                     uint32
	tokenExpiration             time.Time
	localSigningKey             []byte
	localEncryptingKey          []byte
	localInitializationVector   []byte
	remoteSigningKey            []byte
	remoteEncryptingKey         []byte
	remoteInitializationVector  []byte
	encryptionBuffer            []byte
	sendBuffer                  []byte
	receiveBuffer               []byte
	bytesPool                   sync.Pool
	bufferPool                  buffer.PoolAt

	symSignHMAC   hash.Hash
	symVerifyHMAC hash.Hash

	symEncryptingBlockCipher cipher.Block
	symDecryptingBlockCipher cipher.Block
	trace                    bool

	receiveBufferSize      uint32
	sendBufferSize         uint32
	maxResponseMessageSize uint32
	maxResponseChunkCount  uint32
	maxRequestMessageSize  uint32
	maxRequestChunkCount   uint32
	endpointURL            string
	conn                   net.Conn
	closed                 atomic.Bool
	opened                 bool
}

// newServerSecureChannel initializes a new instance of the UaTcpSecureChannel.
func newServerSecureChannel(srv *Server, conn net.Conn, trace bool) *serverSecureChannel {
	ch := &serverSecureChannel{
		srv:                   srv,
		conn:                  conn,
		receiveBufferSize:     srv.maxBufferSize,
		sendBufferSize:        srv.maxBufferSize,
		maxRequestMessageSize: srv.maxMessageSize,
		maxRequestChunkCount:  srv.maxChunkCount,
		bytesPool:             sync.Pool{New: func() any { s := make([]byte, srv.maxBufferSize); return &s }},
		bufferPool:            buffer.NewMemPoolAt(int64(srv.maxBufferSize)),
		trace:                 trace,
		channelID:             srv.getNextChannelID(),
		securityPolicyURI:     ua.SecurityPolicyURINone,
		securityPolicy:        new(ua.SecurityPolicyNone),
		localCertificate:      srv.localCertificate,
		localPrivateKey:       srv.localPrivateKey,
		tokenExpiration:       time.Now().Add(20 * time.Second),
	}
	return ch
}

// LocalEndpoint gets the endpoint for the local application.
func (ch *serverSecureChannel) LocalEndpoint() ua.EndpointDescription {
	ch.RLock()
	defer ch.RUnlock()
	return ch.localEndpoint
}

// RemoteCertificate gets the certificate for the remote application.
func (ch *serverSecureChannel) RemoteCertificate() []byte {
	ch.RLock()
	defer ch.RUnlock()
	return ch.remoteCertificate
}

// RemotePublicKey gets the remote public key.
func (ch *serverSecureChannel) RemotePublicKey() *rsa.PublicKey {
	ch.RLock()
	defer ch.RUnlock()
	return ch.remotePublicKey
}

// ChannelID gets the channel id.
func (ch *serverSecureChannel) ChannelID() uint32 {
	ch.RLock()
	defer ch.RUnlock()
	return ch.channelID
}

func (ch *serverSecureChannel) RemoteAddress() string {
	ch.RLock()
	defer ch.RUnlock()
	if ch.conn == nil || ch.conn.RemoteAddr() == nil {
		return ""
	}
	return ch.conn.RemoteAddr().String()
}

// NamespaceURIs gets the namespace uris.
func (ch *serverSecureChannel) NamespaceURIs() []string {
	return ch.srv.NamespaceUris()
}

// ServerURIs gets the server uris.
func (ch *serverSecureChannel) ServerURIs() []string {
	return ch.srv.ServerUris()
}

// MaxStringLength returns the server's configured maximum string decode length.
func (ch *serverSecureChannel) MaxStringLength() int {
	if ch.srv == nil {
		return 0
	}
	if caps := ch.srv.ServerCapabilities(); caps != nil && caps.MaxStringLength > 0 {
		return int(caps.MaxStringLength)
	}
	return 0
}

// MaxByteStringLength returns the server's configured maximum byte string decode length.
func (ch *serverSecureChannel) MaxByteStringLength() int {
	if ch.srv == nil {
		return 0
	}
	if caps := ch.srv.ServerCapabilities(); caps != nil && caps.MaxByteStringLength > 0 {
		return int(caps.MaxByteStringLength)
	}
	return 0
}

// MaxArrayLength returns the server's configured maximum array decode length.
func (ch *serverSecureChannel) MaxArrayLength() int {
	if ch.srv == nil {
		return 0
	}
	if caps := ch.srv.ServerCapabilities(); caps != nil && caps.MaxArrayLength > 0 {
		return int(caps.MaxArrayLength)
	}
	return 0
}

func (ch *serverSecureChannel) validateRemoteSequenceNumber(seq uint32) bool {
	if !ch.hasRemoteSequenceNumber {
		ch.hasRemoteSequenceNumber = true
		ch.remoteSequenceNumber = seq
		return true
	}
	prev := ch.remoteSequenceNumber
	if prev < math.MaxUint32 && seq == prev+1 {
		ch.remoteSequenceNumber = seq
		return true
	}
	if prev > sequenceWrapThreshold && seq < sequenceWrapTargetMax {
		ch.remoteSequenceNumber = seq
		return true
	}
	return false
}

// SecurityPolicyURI returns the SecurityPolicyURI.
func (ch *serverSecureChannel) SecurityPolicyURI() string {
	ch.RLock()
	defer ch.RUnlock()
	return ch.securityPolicyURI
}

// SecurityMode returns the SecurityMode.
func (ch *serverSecureChannel) SecurityMode() ua.MessageSecurityMode {
	ch.RLock()
	defer ch.RUnlock()
	return ch.securityMode
}

// IsExpired returns true if the life of the current Token is exceeded.
func (ch *serverSecureChannel) IsExpired() bool {
	ch.RLock()
	defer ch.RUnlock()
	return time.Now().After(ch.tokenExpiration)
}

// IsClosed is independent of the channel lock so queued Publish requests can
// be discarded as soon as transport shutdown starts, including while another
// goroutine is completing a failed write.
func (ch *serverSecureChannel) IsClosed() bool {
	return ch == nil || ch.closed.Load()
}

// Open the secure channel to the remote endpoint.
func (ch *serverSecureChannel) Open() error {
	ch.Lock()
	defer ch.Unlock()

	// log.Printf("Opening secure channel.\n")
	buf := *(ch.bytesPool.Get().(*[]byte))
	defer ch.bytesPool.Put(&buf)
	if ch.conn != nil {
		_ = ch.conn.SetReadDeadline(ch.tokenExpiration)
	}
	count, err := ch.read(buf)
	if err != nil {
		return err
	}
	if count == 0 {
		return io.EOF
	}

	var reader = bytes.NewReader(buf[:count])
	var ec = ua.NewEncodingContext()
	var dec = ua.NewBinaryDecoder(reader, ec)

	var msgType uint32
	if err := dec.ReadUInt32(&msgType); err != nil {
		return ua.BadDecodingError
	}
	var msgLen uint32
	if err := dec.ReadUInt32(&msgLen); err != nil {
		return ua.BadDecodingError
	}
	if int(msgLen) != count {
		return ua.BadDecodingError
	}

	var cliProtocolVersion, cliReceiveBufferSize, cliSendBufferSize, cliMaxMessageSize, cliMaxChunkCount uint32
	switch msgType {
	case ua.MessageTypeHello:
		if msgLen < 28 {
			return ua.BadDecodingError
		}
		if err = dec.ReadUInt32(&cliProtocolVersion); err != nil || cliProtocolVersion < protocolVersion {
			return ua.BadProtocolVersionUnsupported
		}
		if err = dec.ReadUInt32(&cliReceiveBufferSize); err != nil {
			return ua.BadDecodingError
		}
		if err = dec.ReadUInt32(&cliSendBufferSize); err != nil {
			return ua.BadDecodingError
		}
		if err = dec.ReadUInt32(&cliMaxMessageSize); err != nil {
			return ua.BadDecodingError
		}
		if err = dec.ReadUInt32(&cliMaxChunkCount); err != nil {
			return ua.BadDecodingError
		}
		if err := dec.ReadString(&ch.endpointURL); err != nil {
			return ua.BadDecodingError
		}
		if cliReceiveBufferSize < 8192 || cliSendBufferSize < 8192 {
			return ua.BadDecodingError
		}
		// log.Printf("-> Hello { ver: %d, rec: %d, snd: %d, msg: %d, chk: %d, ep: %s }\n", remoteProtocolVersion, remoteReceiveBufferSize, remoteSendBufferSize, remoteMaxMessageSize, remoteMaxChunkCount, ch.endpointURL)

	default:
		return ua.BadDecodingError
	}

	var writer = ua.NewWriter(buf)
	var enc = ua.NewBinaryEncoder(writer, ec)

	// limit the receive buffer to what the client can send
	if ch.receiveBufferSize > cliSendBufferSize {
		ch.receiveBufferSize = cliSendBufferSize
	}
	// limit the send buffer to what the client can receive
	if ch.sendBufferSize > cliReceiveBufferSize {
		ch.sendBufferSize = cliReceiveBufferSize
	}
	// limit the max response message size to what the client can receive
	ch.maxResponseMessageSize = cliMaxMessageSize
	// limit the max response chunk count to what the client can receive
	ch.maxResponseChunkCount = cliMaxChunkCount
	enc.WriteUInt32(ua.MessageTypeAck)
	enc.WriteUInt32(uint32(28))
	enc.WriteUInt32(protocolVersion)
	enc.WriteUInt32(ch.receiveBufferSize)
	enc.WriteUInt32(ch.sendBufferSize)
	enc.WriteUInt32(ch.maxRequestMessageSize)
	enc.WriteUInt32(ch.maxRequestChunkCount)
	_, err = ch.write(writer.Bytes())
	if err != nil {
		return err
	}
	// log.Printf("<- Ack { ver: %d, rec: %d, snd: %d, msg: %d, chk: %d, ep: %s }\n", protocolVersion, ch.receiveBufferSize, ch.sendBufferSize, ch.maxReqMessageSize, ch.maxReqChunkCount, ch.conn.RemoteAddr())

	ch.sendBuffer = make([]byte, ch.sendBufferSize)
	ch.receiveBuffer = make([]byte, ch.receiveBufferSize)
	ch.encryptionBuffer = make([]byte, ch.sendBufferSize)

	// read first request, which must be an OpenSecureChannelRequest
	req, rid, err := ch.readRequest()
	if err != nil {
		return err
	}
	oscr, ok := req.(*ua.OpenSecureChannelRequest)
	if !ok {
		return ua.BadDecodingError
	}

	ch.securityMode = oscr.SecurityMode
	ch.localEndpoint, err = ch.srv.matchEndpoint(ch.securityPolicyURI, ch.securityMode)
	// connecting for discovery only
	if err != ua.Good && ch.securityPolicyURI == ua.SecurityPolicyURINone && ch.securityMode == ua.MessageSecurityModeNone {
		ch.discoveryOnly = true
		desc := ch.srv.LocalDescription()
		endpointURL := ch.srv.EndpointURL()
		if len(desc.DiscoveryURLs) > 0 && desc.DiscoveryURLs[0] != "" {
			endpointURL = desc.DiscoveryURLs[0]
		}
		if endpointURL == "" {
			endpointURL = ch.endpointURL
		}
		ch.localEndpoint = ua.EndpointDescription{
			EndpointURL:       endpointURL,
			Server:            desc,
			SecurityMode:      ua.MessageSecurityModeNone,
			SecurityPolicyURI: ua.SecurityPolicyURINone,
			UserIdentityTokens: []ua.UserTokenPolicy{
				{
					PolicyID:          "Anonymous",
					TokenType:         ua.UserTokenTypeAnonymous,
					SecurityPolicyURI: ua.SecurityPolicyURINone,
				},
			},
			TransportProfileURI: ua.TransportProfileURIUaTcpTransport,
			SecurityLevel:       0,
		}
	} else if err != ua.Good {
		return err
	}

	if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
		if ch.securityPolicy == nil {
			return ua.BadSecurityPolicyRejected
		}
		if len(oscr.ClientNonce) < ch.minClientNonceLength() {
			return ua.BadNonceInvalid
		}
		ch.localNonce = getNextNonce(ch.securityPolicy.NonceSize())
	} else {
		ch.localNonce = []byte{}
	}
	ch.remoteNonce = []byte(oscr.ClientNonce)

	if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
		rc := ch.remoteCertificate
		if rc == nil {
			return ua.BadSecurityChecksFailed
		}
		certs, err := x509.ParseCertificates(ch.remoteCertificate)
		if err != nil {
			return ua.BadSecurityChecksFailed
		}
		err = ua.ValidateCertificate(
			certs,
			[]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
			"",
			ch.srv.trustedCertsPath,
			ch.srv.trustedCRLsPath,
			ch.srv.issuerCertsPath,
			ch.srv.issuerCRLsPath,
			ch.srv.rejectedCertsPath,
			false,
			ch.srv.suppressCertificateExpired,
			ch.srv.suppressCertificateChainIncomplete,
			ch.srv.suppressCertificateRevocationUnknown,
		)
		if err != nil {
			return err
		}
		if len(certs) == 0 {
			return ua.BadSecurityChecksFailed
		}
		cert := certs[0]
		pub, ok := cert.PublicKey.(*rsa.PublicKey)
		if !ok || pub == nil || pub.Size() < minRSAModulusBytes {
			return ua.BadSecurityChecksFailed
		}
		if ch.securityPolicy != nil && pub.Size() <= ch.securityPolicy.RSAPaddingSize() {
			return ua.BadSecurityChecksFailed
		}
		ch.remotePublicKey = pub
		if len(cert.URIs) > 0 {
			ch.remoteApplicationURI = cert.URIs[0].String()
		}
	}

	ch.pendingTokenID = ch.getNextTokenID()
	revisedLifetime := oscr.RequestedLifetime
	if revisedLifetime > maxTokenLifetime {
		revisedLifetime = maxTokenLifetime
	}
	if revisedLifetime < minTokenLifetime {
		revisedLifetime = minTokenLifetime
	}
	ch.pendingTokenExpiration = time.Now().Add(time.Duration(revisedLifetime) * time.Millisecond)

	res := &ua.OpenSecureChannelResponse{
		ResponseHeader: ua.ResponseHeader{
			Timestamp:     time.Now(),
			RequestHandle: oscr.Header().RequestHandle,
		},
		ServerProtocolVersion: protocolVersion,
		SecurityToken: ua.ChannelSecurityToken{
			ChannelID:       ch.channelID,
			TokenID:         ch.pendingTokenID,
			CreatedAt:       time.Now(),
			RevisedLifetime: revisedLifetime,
		},
		ServerNonce: ua.ByteString(ch.localNonce),
	}

	err = ch.Write(res, rid)
	if err != nil {
		return err
	}
	ch.tokenExpiration = ch.pendingTokenExpiration
	if ch.conn != nil {
		_ = ch.conn.SetReadDeadline(ch.tokenExpiration)
	}
	ch.opened = true

	// log.Printf("Issued security token. %d , lifetime: %d\n", res.SecurityToken.TokenID, res.SecurityToken.RevisedLifetime)
	return nil
}

// Close the secure channel.
func (ch *serverSecureChannel) Close() error {
	ch.closed.Store(true)
	// ch.conn is immutable after newServerSecureChannel, so closing it without
	// ch.Lock allows server shutdown to abort an in-flight Open() handshake
	// immediately instead of waiting for the 20s initial read deadline.
	if ch.conn != nil {
		ch.conn.Close()
	}
	return nil
}

// Abort the secure channel.
func (ch *serverSecureChannel) Abort(reason ua.StatusCode, message string) error {
	ch.sendingSemaphore.Lock()
	defer ch.sendingSemaphore.Unlock()

	// log.Printf("Aborting secure channel.\n")
	if ch.conn != nil {
		buf := *(ch.bytesPool.Get().(*[]byte))
		defer ch.bytesPool.Put(&buf)
		var writer = ua.NewWriter(buf)
		var ec = ua.NewEncodingContext()
		var enc = ua.NewBinaryEncoder(writer, ec)
		enc.WriteUInt32(ua.MessageTypeError)
		enc.WriteUInt32(uint32(16 + len(message)))
		enc.WriteUInt32(uint32(reason))
		enc.WriteString(message)
		_, _ = ch.writeWithTimeout(writer.Bytes(), 3*time.Second)
		// log.Printf("<- Err { reason: 0x%X, message: %s }\n", uint32(reason), message)
		ch.conn.Close()
	}
	ch.closed.Store(true)
	return nil
}

// Write the service response.
func (ch *serverSecureChannel) Write(res ua.ServiceResponse, id uint32) error {
	if ch.IsClosed() {
		return ua.BadSecureChannelClosed
	}
	if ch.trace {
		b, _ := json.MarshalIndent(res, "", " ")
		log.Printf("%s%s", reflect.TypeOf(res).Elem().Name(), b)
	}
	switch res1 := res.(type) {
	case *ua.OpenSecureChannelResponse:
		return ch.sendOpenSecureChannelResponse(res1, id)
	default:
		return ch.sendServiceResponse(res1, id)
	}
}

// sendOpenSecureChannelResponse sends open secure channel service response on transport channel.
func (ch *serverSecureChannel) sendOpenSecureChannelResponse(res *ua.OpenSecureChannelResponse, id uint32) error {
	ch.sendingSemaphore.Lock()
	defer ch.sendingSemaphore.Unlock()
	var bodyStream = buffer.NewPartitionAt(ch.bufferPool)
	defer bodyStream.Reset()
	var bodyEncoder = ua.NewBinaryEncoder(bodyStream, ch)

	if err := bodyEncoder.WriteNodeID(ua.ObjectIDOpenSecureChannelResponseEncodingDefaultBinary); err != nil {
		return ua.BadEncodingError
	}

	if err := bodyEncoder.Encode(res); err != nil {
		return ua.BadEncodingError
	}

	if i := int64(ch.maxResponseMessageSize); i > 0 && bodyStream.Len() > i {
		return ua.BadResponseTooLarge
	}

	// write chunks
	var chunkCount int
	var bodyCount = int(bodyStream.Len())

	for bodyCount > 0 {
		chunkCount++
		if i := int(ch.maxResponseChunkCount); i > 0 && chunkCount > i {
			return ua.BadResponseTooLarge
		}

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
			if ch.localPrivateKey == nil || ch.remotePublicKey == nil || ch.securityPolicy == nil {
				return ua.BadSecurityChecksFailed
			}
			plainHeaderSize = 16 + len(ch.securityPolicyURI) + 28 + len(ch.localCertificate)
			signatureSize = ch.localPrivateKey.Size()
			cipherTextBlockSize = ch.remotePublicKey.Size()
			plainTextBlockSize = cipherTextBlockSize - ch.securityPolicy.RSAPaddingSize()
			if cipherTextBlockSize < minRSAModulusBytes || plainTextBlockSize <= 0 {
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
			plainHeaderSize = int(16 + len(ch.securityPolicyURI) + 8)
			signatureSize = 0
			paddingHeaderSize = 0
			paddingSize = 0
			cipherTextBlockSize = 1
			plainTextBlockSize = 1
			maxBodySize = int(ch.sendBufferSize) - plainHeaderSize - sequenceHeaderSize - paddingHeaderSize - signatureSize
			if maxBodySize <= 0 {
				return ua.BadEncodingError
			}
			if bodyCount < maxBodySize {
				bodySize = bodyCount
			} else {
				bodySize = maxBodySize
			}
			chunkSize = plainHeaderSize + sequenceHeaderSize + bodySize + paddingSize + paddingHeaderSize + signatureSize
		}

		var stream = ua.NewWriter(ch.sendBuffer)
		var encoder = ua.NewBinaryEncoder(stream, ch)

		// header
		encoder.WriteUInt32(ua.MessageTypeOpenFinal)
		encoder.WriteUInt32(uint32(chunkSize))
		encoder.WriteUInt32(ch.channelID)

		// asymmetric security header
		encoder.WriteString(ch.securityPolicyURI)
		if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
			encoder.WriteByteArray(ch.localCertificate)
			thumbprint := sha1.Sum(ch.remoteCertificate)
			encoder.WriteByteArray(thumbprint[:])
		} else {
			encoder.WriteByteArray(nil)
			encoder.WriteByteArray(nil)
		}

		if plainHeaderSize != stream.Len() {
			return ua.BadEncodingError
		}

		// sequence header
		encoder.WriteUInt32(ch.getNextSequenceNumber())
		encoder.WriteUInt32(id)

		// body
		_, err := io.CopyN(stream, bodyStream, int64(bodySize))
		if err != nil {
			return err
		}
		bodyCount -= bodySize

		// padding
		if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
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

		if bodyCount > 0 {
			return ua.BadEncodingError
		}

		// sign
		if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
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
		if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
			plaintextLen := stream.Len()
			copy(ch.encryptionBuffer, stream.Bytes()[:plainHeaderSize])
			plainText := make([]byte, plainTextBlockSize)
			jj := plainHeaderSize
			for ii := plainHeaderSize; ii < plaintextLen; ii += plainTextBlockSize {
				copy(plainText, stream.Bytes()[ii:])
				// encrypt with remote public key.
				cipherText, err := ch.securityPolicy.RSAEncrypt(ch.remotePublicKey, plainText)
				if err != nil {
					return err
				}
				if len(cipherText) != cipherTextBlockSize {
					return ua.BadEncodingError
				}
				copy(ch.encryptionBuffer[jj:], cipherText)
				jj += cipherTextBlockSize
			}
			if jj != chunkSize {
				return ua.BadEncodingError
			}
			// pass buffer to transport
			_, err := ch.write(ch.encryptionBuffer[:chunkSize])
			if err != nil {
				return err
			}

		} else {

			if stream.Len() != chunkSize {
				return ua.BadEncodingError
			}
			// pass buffer to transport
			_, err := ch.write(stream.Bytes())
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// sendServiceResponse sends the service response on transport channel.
func (ch *serverSecureChannel) sendServiceResponse(response ua.ServiceResponse, id uint32) error {
	ch.sendingSemaphore.Lock()
	defer ch.sendingSemaphore.Unlock()
	var bodyStream = buffer.NewPartitionAt(ch.bufferPool)
	defer bodyStream.Reset()
	var bodyEncoder = ua.NewBinaryEncoder(bodyStream, ch)

	switch res := response.(type) {

	// frequent
	case *ua.PublishResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDPublishResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.ReadResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDReadResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.BrowseResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDBrowseResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.BrowseNextResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDBrowseNextResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.TranslateBrowsePathsToNodeIDsResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDTranslateBrowsePathsToNodeIDsResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.WriteResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDWriteResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CallResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCallResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.HistoryReadResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDHistoryReadResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}

	// moderate
	case *ua.GetEndpointsResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDGetEndpointsResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CreateSessionResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCreateSessionResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.ActivateSessionResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDActivateSessionResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CloseSessionResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCloseSessionResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CreateMonitoredItemsResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCreateMonitoredItemsResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.DeleteMonitoredItemsResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDDeleteMonitoredItemsResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CreateSubscriptionResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCreateSubscriptionResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.DeleteSubscriptionsResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDDeleteSubscriptionsResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.SetPublishingModeResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDSetPublishingModeResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.ServiceFault:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDServiceFaultEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}

		// rare
	case *ua.ModifyMonitoredItemsResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDModifyMonitoredItemsResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.SetMonitoringModeResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDSetMonitoringModeResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.SetTriggeringResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDSetTriggeringResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.ModifySubscriptionResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDModifySubscriptionResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.RepublishResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDRepublishResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.TransferSubscriptionsResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDTransferSubscriptionsResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.FindServersResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDFindServersResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.FindServersOnNetworkResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDFindServersOnNetworkResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.RegisterServerResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDRegisterServerResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.RegisterServer2Response:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDRegisterServer2ResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.CancelResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDCancelResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.AddNodesResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDAddNodesResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.AddReferencesResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDAddReferencesResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.DeleteNodesResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDDeleteNodesResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.DeleteReferencesResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDDeleteReferencesResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.RegisterNodesResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDRegisterNodesResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.UnregisterNodesResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDUnregisterNodesResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.QueryFirstResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDQueryFirstResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.QueryNextResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDQueryNextResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	case *ua.HistoryUpdateResponse:
		if err := bodyEncoder.WriteNodeID(ua.ObjectIDHistoryUpdateResponseEncodingDefaultBinary); err != nil {
			return ua.BadEncodingError
		}
		if err := bodyEncoder.Encode(res); err != nil {
			return ua.BadEncodingError
		}
	default:
		return ua.BadEncodingError
	}

	if i := int64(ch.maxResponseMessageSize); i > 0 && bodyStream.Len() > i {
		return ua.BadResponseTooLarge
	}

	var chunkCount int
	var bodyCount = int(bodyStream.Len())
	var signatureSize = ch.securityPolicy.SymSignatureSize()
	var encryptionBlockSize = ch.securityPolicy.SymEncryptionBlockSize()

	for bodyCount > 0 {
		chunkCount++
		if i := int(ch.maxResponseChunkCount); i > 0 && chunkCount > i {
			return ua.BadResponseTooLarge
		}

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

		var stream = ua.NewWriter(ch.sendBuffer)
		var encoder = ua.NewBinaryEncoder(stream, ch)

		// header
		if bodyCount > bodySize {
			encoder.WriteUInt32(ua.MessageTypeChunk)
		} else {
			encoder.WriteUInt32(ua.MessageTypeFinal)
		}
		encoder.WriteUInt32(uint32(chunkSize))
		encoder.WriteUInt32(ch.channelID)

		// symmetric security header
		encoder.WriteUInt32(ch.tokenID)

		if plainHeaderSize != stream.Len() {
			return ua.BadEncodingError
		}

		// sequence header
		encoder.WriteUInt32(ch.getNextSequenceNumber())
		encoder.WriteUInt32(id)

		// body
		_, err := io.CopyN(stream, bodyStream, int64(bodySize))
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
		if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
			ch.symSignHMAC.Reset()
			if _, err := ch.symSignHMAC.Write(stream.Bytes()); err != nil {
				return err
			}
			signature := ch.symSignHMAC.Sum(nil)
			if _, err = stream.Write(signature); err != nil {
				return err
			}
		}

		// encrypt
		if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
			symEncryptor := cipher.NewCBCEncrypter(ch.symEncryptingBlockCipher, ch.localInitializationVector)
			symEncryptor.CryptBlocks(stream.Bytes()[plainHeaderSize:], stream.Bytes()[plainHeaderSize:])
		}

		// pass buffer to transport
		_, err = ch.write(stream.Bytes())
		if err != nil {
			return err
		}
	}

	return nil
}

// readRequest receives next service request from transport channel.
func (ch *serverSecureChannel) readRequest() (ua.ServiceRequest, uint32, error) {
	ch.receivingSemaphore.Lock()
	defer ch.receivingSemaphore.Unlock()
	var req ua.ServiceRequest
	var id uint32
	var plainHeaderSize int
	var paddingHeaderSize int
	var bodySize int
	var paddingSize int
	var channelID uint32
	var newTokenID uint32

	var bodyStream = buffer.NewPartitionAt(ch.bufferPool)
	defer bodyStream.Reset()
	var bodyDecoder = ua.NewBinaryDecoder(bodyStream, ch)

	// read chunks
	var chunkCount int32
	var isFinal bool

	for !isFinal {
		chunkCount++
		if i := int32(ch.maxRequestChunkCount); i > 0 && chunkCount > i {
			return nil, 0, ua.BadRequestTooLarge
		}

		count, err := ch.read(ch.receiveBuffer)
		if err != nil {
			// Preserve the transport error so the embedding server can distinguish
			// EOF, connection resets and deadline timeouts in its diagnostics. The
			// previous implementation collapsed every transport failure into
			// BadSecureChannelClosed, which made field disconnects impossible to
			// diagnose after the fact.
			return nil, 0, err
		}
		if count == 0 {
			return nil, 0, io.EOF
		}

		var stream = bytes.NewReader(ch.receiveBuffer[0:count])
		var decoder = ua.NewBinaryDecoder(stream, ch)

		var messageType uint32
		if err := decoder.ReadUInt32(&messageType); err != nil {
			return nil, 0, err
		}
		var messageLength uint32
		if err := decoder.ReadUInt32(&messageLength); err != nil {
			return nil, 0, err
		}

		if count != int(messageLength) {
			return nil, 0, ua.BadDecodingError
		}

		switch messageType {
		case ua.MessageTypeChunk, ua.MessageTypeFinal, ua.MessageTypeCloseFinal:
			if !ch.opened {
				return nil, 0, ua.BadDecodingError
			}
			if messageType == ua.MessageTypeCloseFinal && chunkCount > 1 {
				return nil, 0, ua.BadDecodingError
			}
			plainHeaderSize = 16
			if int(messageLength) > count || int(messageLength) < plainHeaderSize+sequenceHeaderSize {
				return nil, 0, ua.BadDecodingError
			}

			// header
			if err := decoder.ReadUInt32(&channelID); err != nil {
				return nil, 0, ua.BadDecodingError
			}
			if channelID != ch.channelID {
				return nil, 0, ua.BadTCPSecureChannelUnknown
			}

			// symmetric security header
			if err = decoder.ReadUInt32(&newTokenID); err != nil {
				return nil, 0, ua.BadDecodingError
			}
			if newTokenID == 0 {
				return nil, 0, ua.BadSecureChannelTokenUnknown
			}

			var symSignatureSize int
			if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
				symSignatureSize = ch.securityPolicy.SymSignatureSize()
				if int(messageLength)-symSignatureSize < plainHeaderSize+sequenceHeaderSize {
					return nil, 0, ua.BadDecodingError
				}
			}

			// Derive candidate keys for a pending token without mutating channel state
			// until HMAC verification succeeds.
			switchingToken := ch.tokenID != newTokenID
			var (
				useRemoteIV          []byte
				useDecryptBlock      cipher.Block
				useVerifyHMAC        hash.Hash
				nextRemoteSigningKey []byte
				nextRemoteEncKey     []byte
				nextRemoteIV         []byte
				nextLocalSigningKey  []byte
				nextLocalEncKey      []byte
				nextLocalIV          []byte
				nextLocalCipher      cipher.Block
			)
			if switchingToken {
				if newTokenID != ch.pendingTokenID {
					return nil, 0, ua.BadSecureChannelTokenUnknown
				}
				if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
					nextRemoteSigningKey = make([]byte, ch.securityPolicy.SymSignatureKeySize())
					nextRemoteEncKey = make([]byte, ch.securityPolicy.SymEncryptionKeySize())
					nextRemoteIV = make([]byte, ch.securityPolicy.SymEncryptionBlockSize())

					remoteSecurityKey := calculatePSHA(ch.localNonce, ch.remoteNonce, len(nextRemoteSigningKey)+len(nextRemoteEncKey)+len(nextRemoteIV), ch.securityPolicyURI)
					jj := copy(nextRemoteSigningKey, remoteSecurityKey)
					jj += copy(nextRemoteEncKey, remoteSecurityKey[jj:])
					copy(nextRemoteIV, remoteSecurityKey[jj:])

					if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
						c, err := aes.NewCipher(nextRemoteEncKey)
						if err != nil {
							return nil, 0, ua.BadDecodingError
						}
						useDecryptBlock = c
					}
					useRemoteIV = nextRemoteIV
					useVerifyHMAC = ch.securityPolicy.SymHMACFactory(nextRemoteSigningKey)

					nextLocalSigningKey = make([]byte, ch.securityPolicy.SymSignatureKeySize())
					nextLocalEncKey = make([]byte, ch.securityPolicy.SymEncryptionKeySize())
					nextLocalIV = make([]byte, ch.securityPolicy.SymEncryptionBlockSize())

					localSecurityKey := calculatePSHA(ch.remoteNonce, ch.localNonce, len(nextLocalSigningKey)+len(nextLocalEncKey)+len(nextLocalIV), ch.securityPolicyURI)
					jj = copy(nextLocalSigningKey, localSecurityKey)
					jj += copy(nextLocalEncKey, localSecurityKey[jj:])
					copy(nextLocalIV, localSecurityKey[jj:])

					if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
						c, err := aes.NewCipher(nextLocalEncKey)
						if err != nil {
							return nil, 0, ua.BadDecodingError
						}
						nextLocalCipher = c
					}
				}
			} else {
				useRemoteIV = ch.remoteInitializationVector
				useDecryptBlock = ch.symDecryptingBlockCipher
				useVerifyHMAC = ch.symVerifyHMAC
			}

			// decrypt
			if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
				if useDecryptBlock == nil {
					return nil, 0, ua.BadSecurityChecksFailed
				}
				span := ch.receiveBuffer[plainHeaderSize:count]
				if len(span) == 0 || len(span)%useDecryptBlock.BlockSize() != 0 {
					return nil, 0, ua.BadDecodingError
				}
				symDecryptor := cipher.NewCBCDecrypter(useDecryptBlock, useRemoteIV)
				symDecryptor.CryptBlocks(span, span)
			}

			// verify
			sigEnd := int(messageLength)
			sigStart := sigEnd - symSignatureSize
			if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
				if useVerifyHMAC == nil {
					return nil, 0, ua.BadSecurityChecksFailed
				}
				if sigStart < plainHeaderSize+sequenceHeaderSize || sigStart > sigEnd {
					return nil, 0, ua.BadDecodingError
				}
				useVerifyHMAC.Reset()
				if _, err := useVerifyHMAC.Write(ch.receiveBuffer[:sigStart]); err != nil {
					return nil, 0, ua.BadDecodingError
				}
				sig := useVerifyHMAC.Sum(nil)
				if !hmac.Equal(sig, ch.receiveBuffer[sigStart:sigEnd]) {
					return nil, 0, ua.BadSecurityChecksFailed
				}
			}

			// Read and validate sequence header after decryption/HMAC verification
			// and before committing any pending token switch.
			var seq uint32
			if err = decoder.ReadUInt32(&seq); err != nil {
				return nil, 0, ua.BadDecodingError
			}
			if !ch.validateRemoteSequenceNumber(seq) {
				return nil, 0, ua.BadSecurityChecksFailed
			}
			var chunkReqID uint32
			if err = decoder.ReadUInt32(&chunkReqID); err != nil {
				return nil, 0, ua.BadDecodingError
			}
			if chunkCount > 1 && chunkReqID != id {
				return nil, 0, ua.BadDecodingError
			}
			id = chunkReqID

			// Commit pending token and symmetric sending/receiving keys ONLY after
			// HMAC and sequence verification succeed.
			if switchingToken {
				if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
					ch.remoteSigningKey = nextRemoteSigningKey
					ch.remoteEncryptingKey = nextRemoteEncKey
					ch.remoteInitializationVector = nextRemoteIV
					ch.symVerifyHMAC = useVerifyHMAC
					if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
						ch.symDecryptingBlockCipher = useDecryptBlock
					}

					// Switch tokenID together with sending keys under sendingSemaphore so
					// concurrent sendServiceResponse never tags old-key frames with the new tokenID.
					ch.sendingSemaphore.Lock()
					ch.localSigningKey = nextLocalSigningKey
					ch.localEncryptingKey = nextLocalEncKey
					ch.localInitializationVector = nextLocalIV
					ch.symSignHMAC = ch.securityPolicy.SymHMACFactory(ch.localSigningKey)
					if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
						ch.symEncryptingBlockCipher = nextLocalCipher
					}
					ch.tokenID = ch.pendingTokenID
					ch.sendingSemaphore.Unlock()
				} else {
					ch.sendingSemaphore.Lock()
					ch.tokenID = ch.pendingTokenID
					ch.sendingSemaphore.Unlock()
				}

				ch.Lock()
				ch.tokenExpiration = ch.pendingTokenExpiration
				expiration := ch.tokenExpiration
				ch.Unlock()
				if ch.conn != nil {
					_ = ch.conn.SetReadDeadline(expiration)
				}
			}

			// body
			var symEncryptionBlockSize = ch.securityPolicy.SymEncryptionBlockSize()
			if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt {
				if symEncryptionBlockSize > 256 {
					paddingHeaderSize = 2
					start := sigStart - paddingHeaderSize
					if start < plainHeaderSize+sequenceHeaderSize {
						return nil, 0, ua.BadDecodingError
					}
					paddingSize = int(binary.LittleEndian.Uint16(ch.receiveBuffer[start : start+2]))
				} else {
					paddingHeaderSize = 1
					start := sigStart - paddingHeaderSize
					if start < plainHeaderSize+sequenceHeaderSize {
						return nil, 0, ua.BadDecodingError
					}
					paddingSize = int(ch.receiveBuffer[start])
				}
				if paddingSize < 0 {
					return nil, 0, ua.BadDecodingError
				}
				bodySize = sigStart - plainHeaderSize - sequenceHeaderSize - paddingSize - paddingHeaderSize
			} else {
				bodySize = sigStart - plainHeaderSize - sequenceHeaderSize
			}
			if bodySize < 0 || plainHeaderSize+sequenceHeaderSize+bodySize > sigStart {
				return nil, 0, ua.BadDecodingError
			}

			m := plainHeaderSize + sequenceHeaderSize
			n := m + bodySize
			if _, err := bodyStream.Write(ch.receiveBuffer[m:n]); err != nil {
				return nil, 0, err
			}
			isFinal = messageType != ua.MessageTypeChunk

		case ua.MessageTypeOpenFinal:
			if chunkCount > 1 {
				return nil, 0, ua.BadDecodingError
			}
			// header
			if err = decoder.ReadUInt32(&channelID); err != nil {
				return nil, 0, ua.BadDecodingError
			}
			// asymmetric header
			var securityPolicyURI string
			if err := decoder.ReadString(&securityPolicyURI); err != nil {
				return nil, 0, ua.BadDecodingError
			}
			var remoteCertificate []byte
			if err := decoder.ReadByteArray(&remoteCertificate); err != nil {
				return nil, 0, ua.BadDecodingError
			}
			var remoteCertificateThumbprint []byte
			if err := decoder.ReadByteArray(&remoteCertificateThumbprint); err != nil {
				return nil, 0, ua.BadDecodingError
			}
			plainHeaderSize = count - stream.Len()

			if ch.opened {
				// Renewal must stay bound to the established channel ID, security policy,
				// and client certificate without mutating channel security state.
				if channelID != ch.channelID {
					return nil, 0, ua.BadSecureChannelIDInvalid
				}
				if securityPolicyURI != ch.securityPolicyURI {
					return nil, 0, ua.BadSecurityPolicyRejected
				}
				if ch.securityPolicyURI != ua.SecurityPolicyURINone {
					if !bytes.Equal(remoteCertificate, ch.remoteCertificate) {
						return nil, 0, ua.BadSecurityChecksFailed
					}
				}
			} else {
				// Reject disabled/unconfigured security policies BEFORE touching the
				// server private key or calling RSADecrypt (blocks Bleichenbacher oracle
				// on disabled Basic128Rsa15).
				if ch.srv != nil && !ch.srv.isSecurityPolicyAllowed(securityPolicyURI) {
					return nil, 0, ua.BadSecurityPolicyRejected
				}
				var securityPolicy ua.SecurityPolicy
				switch securityPolicyURI {
				case ua.SecurityPolicyURINone:
					securityPolicy = new(ua.SecurityPolicyNone)

				case ua.SecurityPolicyURIBasic128Rsa15:
					securityPolicy = new(ua.SecurityPolicyBasic128Rsa15)

				case ua.SecurityPolicyURIBasic256:
					securityPolicy = new(ua.SecurityPolicyBasic256)

				case ua.SecurityPolicyURIBasic256Sha256:
					securityPolicy = new(ua.SecurityPolicyBasic256Sha256)

				case ua.SecurityPolicyURIAes128Sha256RsaOaep:
					securityPolicy = new(ua.SecurityPolicyAes128Sha256RsaOaep)

				case ua.SecurityPolicyURIAes256Sha256RsaPss:
					securityPolicy = new(ua.SecurityPolicyAes256Sha256RsaPss)

				default:
					return nil, 0, ua.BadSecurityPolicyRejected
				}

				if securityPolicyURI != ua.SecurityPolicyURINone {
					if ch.localCertificate == nil || ch.localPrivateKey == nil || len(remoteCertificate) == 0 {
						return nil, 0, ua.BadSecurityChecksFailed
					}
					crts, err := x509.ParseCertificates(remoteCertificate)
					if err != nil || len(crts) == 0 {
						return nil, 0, ua.BadSecurityChecksFailed
					}
					pub, ok := crts[0].PublicKey.(*rsa.PublicKey)
					if !ok || pub == nil || pub.Size() < minRSAModulusBytes || pub.Size() <= securityPolicy.RSAPaddingSize() {
						return nil, 0, ua.BadSecurityChecksFailed
					}
					if ch.localPrivateKey.Size() < minRSAModulusBytes || ch.localPrivateKey.Size() <= securityPolicy.RSAPaddingSize() {
						return nil, 0, ua.BadSecurityChecksFailed
					}
					ch.remotePublicKey = pub
				}

				ch.securityPolicyURI = securityPolicyURI
				ch.securityPolicy = securityPolicy
				ch.remoteCertificate = remoteCertificate
				ch.remoteCertificateThumbprint = remoteCertificateThumbprint
			}

			// decrypt & verify
			if ch.securityPolicyURI != ua.SecurityPolicyURINone {
				if ch.localCertificate == nil || ch.localPrivateKey == nil || ch.remotePublicKey == nil {
					return nil, 0, ua.BadSecurityChecksFailed
				}

				cipherTextBlockSize := ch.localPrivateKey.Size()
				encryptedLen := int(messageLength) - plainHeaderSize
				if cipherTextBlockSize <= 0 || encryptedLen <= 0 || encryptedLen%cipherTextBlockSize != 0 {
					return nil, 0, ua.BadDecodingError
				}
				cipherText := make([]byte, cipherTextBlockSize)
				jj := plainHeaderSize
				for ii := plainHeaderSize; ii < int(messageLength); ii += cipherTextBlockSize {
					copy(cipherText, ch.receiveBuffer[ii:ii+cipherTextBlockSize])
					// decrypt with local private key.
					plainText, err := ch.securityPolicy.RSADecrypt(ch.localPrivateKey, cipherText)
					if err != nil {
						return nil, 0, ua.BadSecurityChecksFailed
					}
					jj += copy(ch.receiveBuffer[jj:], plainText)
				}

				messageLength = uint32(jj) // msg is shorter after decryption

				// verify with remote public key.
				sigEnd := int(messageLength)
				sigStart := sigEnd - ch.remotePublicKey.Size()
				if sigStart < plainHeaderSize+sequenceHeaderSize || sigStart > sigEnd {
					return nil, 0, ua.BadDecodingError
				}
				err := ch.securityPolicy.RSAVerify(ch.remotePublicKey, ch.receiveBuffer[:sigStart], ch.receiveBuffer[sigStart:sigEnd])
				if err != nil {
					return nil, 0, ua.BadSecurityChecksFailed
				}
			} else if plainHeaderSize+sequenceHeaderSize > int(messageLength) {
				return nil, 0, ua.BadDecodingError
			}

			// sequence header
			var seq uint32
			if err := decoder.ReadUInt32(&seq); err != nil {
				return nil, 0, ua.BadDecodingError
			}
			if !ch.validateRemoteSequenceNumber(seq) {
				return nil, 0, ua.BadSecurityChecksFailed
			}

			if err := decoder.ReadUInt32(&id); err != nil {
				return nil, 0, ua.BadDecodingError
			}

			// body
			if ch.securityPolicyURI != ua.SecurityPolicyURINone {
				cipherTextBlockSize := ch.localPrivateKey.Size()
				signatureSize := ch.remotePublicKey.Size()
				sigStart := int(messageLength) - signatureSize
				if cipherTextBlockSize > 256 {
					paddingHeaderSize = 2
					start := sigStart - paddingHeaderSize
					if start < plainHeaderSize+sequenceHeaderSize {
						return nil, 0, ua.BadDecodingError
					}
					paddingSize = int(binary.LittleEndian.Uint16(ch.receiveBuffer[start : start+2]))
				} else {
					paddingHeaderSize = 1
					start := sigStart - paddingHeaderSize
					if start < plainHeaderSize+sequenceHeaderSize {
						return nil, 0, ua.BadDecodingError
					}
					paddingSize = int(ch.receiveBuffer[start])
				}
				if paddingSize < 0 {
					return nil, 0, ua.BadDecodingError
				}
				bodySize = sigStart - plainHeaderSize - sequenceHeaderSize - paddingSize - paddingHeaderSize
				if bodySize < 0 || plainHeaderSize+sequenceHeaderSize+bodySize > sigStart {
					return nil, 0, ua.BadDecodingError
				}
			} else {
				bodySize = int(messageLength) - plainHeaderSize - sequenceHeaderSize
				if bodySize < 0 || plainHeaderSize+sequenceHeaderSize+bodySize > int(messageLength) {
					return nil, 0, ua.BadDecodingError
				}
			}

			m := plainHeaderSize + sequenceHeaderSize
			n := m + bodySize
			if _, err := bodyStream.Write(ch.receiveBuffer[m:n]); err != nil {
				return nil, 0, err
			}

			isFinal = messageType == ua.MessageTypeOpenFinal

		case ua.MessageTypeError, ua.MessageTypeAbort:
			var statusCode uint32
			if err := decoder.ReadUInt32(&statusCode); err != nil {
				return nil, 0, ua.BadDecodingError
			}
			var message string
			if err := decoder.ReadString(&message); err != nil {
				return nil, 0, ua.BadDecodingError
			}
			log.Printf("Client sent error or abort. %s %s\n", ua.StatusCode(statusCode).Error(), message)
			return nil, 0, ua.StatusCode(statusCode)

		default:
			return nil, 0, ua.BadUnknownResponse
		}

		if i := int64(ch.maxRequestMessageSize); i > 0 && bodyStream.Len() > i {
			return nil, 0, ua.BadRequestTooLarge
		}
	}

	var nodeID ua.NodeID
	if err := bodyDecoder.ReadNodeID(&nodeID); err != nil {
		return nil, 0, ua.BadDecodingError
	}
	if !ch.opened && nodeID != ua.ObjectIDOpenSecureChannelRequestEncodingDefaultBinary {
		return nil, 0, ua.BadDecodingError
	}
	if ch.discoveryOnly {
		switch nodeID {
		case ua.ObjectIDGetEndpointsRequestEncodingDefaultBinary,
			ua.ObjectIDFindServersRequestEncodingDefaultBinary,
			ua.ObjectIDOpenSecureChannelRequestEncodingDefaultBinary,
			ua.ObjectIDCloseSecureChannelRequestEncodingDefaultBinary:
		default:
			if ch.srv != nil && ch.srv.serverDiagnosticsSummary != nil {
				atomic.AddUint32(&ch.srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
				atomic.AddUint32(&ch.srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			}
			ch.Abort(ua.BadSecurityPolicyRejected, "")
			return nil, 0, ua.BadSecurityPolicyRejected
		}
	}
	var temp any
	switch nodeID {

	// frequent
	case ua.ObjectIDPublishRequestEncodingDefaultBinary:
		temp = new(ua.PublishRequest)
	case ua.ObjectIDReadRequestEncodingDefaultBinary:
		temp = new(ua.ReadRequest)
	case ua.ObjectIDBrowseRequestEncodingDefaultBinary:
		temp = new(ua.BrowseRequest)
	case ua.ObjectIDBrowseNextRequestEncodingDefaultBinary:
		temp = new(ua.BrowseNextRequest)
	case ua.ObjectIDTranslateBrowsePathsToNodeIDsRequestEncodingDefaultBinary:
		temp = new(ua.TranslateBrowsePathsToNodeIDsRequest)
	case ua.ObjectIDWriteRequestEncodingDefaultBinary:
		temp = new(ua.WriteRequest)
	case ua.ObjectIDCallRequestEncodingDefaultBinary:
		temp = new(ua.CallRequest)
	case ua.ObjectIDHistoryReadRequestEncodingDefaultBinary:
		temp = new(ua.HistoryReadRequest)

	// moderate
	case ua.ObjectIDGetEndpointsRequestEncodingDefaultBinary:
		temp = new(ua.GetEndpointsRequest)
	case ua.ObjectIDOpenSecureChannelRequestEncodingDefaultBinary:
		temp = new(ua.OpenSecureChannelRequest)
	case ua.ObjectIDCloseSecureChannelRequestEncodingDefaultBinary:
		temp = new(ua.CloseSecureChannelRequest)
	case ua.ObjectIDCreateSessionRequestEncodingDefaultBinary:
		temp = new(ua.CreateSessionRequest)
	case ua.ObjectIDActivateSessionRequestEncodingDefaultBinary:
		temp = new(ua.ActivateSessionRequest)
	case ua.ObjectIDCloseSessionRequestEncodingDefaultBinary:
		temp = new(ua.CloseSessionRequest)
	case ua.ObjectIDCreateMonitoredItemsRequestEncodingDefaultBinary:
		temp = new(ua.CreateMonitoredItemsRequest)
	case ua.ObjectIDDeleteMonitoredItemsRequestEncodingDefaultBinary:
		temp = new(ua.DeleteMonitoredItemsRequest)
	case ua.ObjectIDCreateSubscriptionRequestEncodingDefaultBinary:
		temp = new(ua.CreateSubscriptionRequest)
	case ua.ObjectIDDeleteSubscriptionsRequestEncodingDefaultBinary:
		temp = new(ua.DeleteSubscriptionsRequest)
	case ua.ObjectIDSetPublishingModeRequestEncodingDefaultBinary:
		temp = new(ua.SetPublishingModeRequest)

		// rare
	case ua.ObjectIDModifyMonitoredItemsRequestEncodingDefaultBinary:
		temp = new(ua.ModifyMonitoredItemsRequest)
	case ua.ObjectIDSetMonitoringModeRequestEncodingDefaultBinary:
		temp = new(ua.SetMonitoringModeRequest)
	case ua.ObjectIDSetTriggeringRequestEncodingDefaultBinary:
		temp = new(ua.SetTriggeringRequest)
	case ua.ObjectIDModifySubscriptionRequestEncodingDefaultBinary:
		temp = new(ua.ModifySubscriptionRequest)
	case ua.ObjectIDRepublishRequestEncodingDefaultBinary:
		temp = new(ua.RepublishRequest)
	case ua.ObjectIDTransferSubscriptionsRequestEncodingDefaultBinary:
		temp = new(ua.TransferSubscriptionsRequest)
	case ua.ObjectIDFindServersRequestEncodingDefaultBinary:
		temp = new(ua.FindServersRequest)
	case ua.ObjectIDFindServersOnNetworkRequestEncodingDefaultBinary:
		temp = new(ua.FindServersOnNetworkRequest)
	case ua.ObjectIDRegisterServerRequestEncodingDefaultBinary:
		temp = new(ua.RegisterServerRequest)
	case ua.ObjectIDRegisterServer2RequestEncodingDefaultBinary:
		temp = new(ua.RegisterServer2Request)
	case ua.ObjectIDCancelRequestEncodingDefaultBinary:
		temp = new(ua.CancelRequest)
	case ua.ObjectIDAddNodesRequestEncodingDefaultBinary:
		temp = new(ua.AddNodesRequest)
	case ua.ObjectIDAddReferencesRequestEncodingDefaultBinary:
		temp = new(ua.AddReferencesRequest)
	case ua.ObjectIDDeleteNodesRequestEncodingDefaultBinary:
		temp = new(ua.DeleteNodesRequest)
	case ua.ObjectIDDeleteReferencesRequestEncodingDefaultBinary:
		temp = new(ua.DeleteReferencesRequest)
	case ua.ObjectIDRegisterNodesRequestEncodingDefaultBinary:
		temp = new(ua.RegisterNodesRequest)
	case ua.ObjectIDUnregisterNodesRequestEncodingDefaultBinary:
		temp = new(ua.UnregisterNodesRequest)
	case ua.ObjectIDQueryFirstRequestEncodingDefaultBinary:
		temp = new(ua.QueryFirstRequest)
	case ua.ObjectIDQueryNextRequestEncodingDefaultBinary:
		temp = new(ua.QueryNextRequest)
	case ua.ObjectIDHistoryUpdateRequestEncodingDefaultBinary:
		temp = new(ua.HistoryUpdateRequest)
	default:
		return nil, 0, ua.BadDecodingError
	}

	// decode fields from message stream
	if err := bodyDecoder.Decode(temp); err != nil {
		if sc, ok := err.(ua.StatusCode); ok {
			return nil, 0, sc
		}
		return nil, 0, ua.BadDecodingError
	}
	req = temp.(ua.ServiceRequest)

	if ch.trace {
		b, _ := json.MarshalIndent(req, "", " ")
		log.Printf("%s%s", reflect.TypeOf(req).Elem().Name(), b)
	}

	return req, id, nil
}

func (ch *serverSecureChannel) handleOpenSecureChannel(requestid uint32, req *ua.OpenSecureChannelRequest) error {
	if req.RequestType != ua.SecurityTokenRequestTypeRenew {
		return ua.BadSecurityChecksFailed
	}
	if req.SecurityMode != ch.securityMode {
		return ua.BadSecurityModeRejected
	}

	if ch.securityMode == ua.MessageSecurityModeSignAndEncrypt || ch.securityMode == ua.MessageSecurityModeSign {
		if ch.securityPolicy == nil {
			return ua.BadSecurityPolicyRejected
		}
		if len(req.ClientNonce) < ch.minClientNonceLength() {
			return ua.BadNonceInvalid
		}
		ch.localNonce = getNextNonce(ch.securityPolicy.NonceSize())
	} else {
		ch.localNonce = []byte{}
	}
	ch.remoteNonce = []byte(req.ClientNonce)

	ch.pendingTokenID = ch.getNextTokenID()
	revisedLifetime := req.RequestedLifetime
	if revisedLifetime > maxTokenLifetime {
		revisedLifetime = maxTokenLifetime
	}
	if revisedLifetime < minTokenLifetime {
		revisedLifetime = minTokenLifetime
	}
	ch.pendingTokenExpiration = time.Now().Add(time.Duration(revisedLifetime) * time.Millisecond)

	res := &ua.OpenSecureChannelResponse{
		ResponseHeader: ua.ResponseHeader{
			Timestamp:     time.Now(),
			RequestHandle: req.Header().RequestHandle,
		},
		ServerProtocolVersion: protocolVersion,
		SecurityToken: ua.ChannelSecurityToken{
			ChannelID:       ch.channelID,
			TokenID:         ch.pendingTokenID,
			CreatedAt:       time.Now(),
			RevisedLifetime: revisedLifetime,
		},
		ServerNonce: ua.ByteString(ch.localNonce),
	}
	err := ch.Write(res, requestid)
	if err != nil {
		return err
	}
	// log.Printf("Renewed security token. %d , lifetime: %d\n", res.SecurityToken.TokenID, res.SecurityToken.RevisedLifetime)
	return nil
}

func (ch *serverSecureChannel) minClientNonceLength() int {
	if ch.securityPolicy == nil {
		return nonceLength
	}
	minNonce := ch.securityPolicy.NonceSize()
	if ch.securityPolicyURI == ua.SecurityPolicyURIBasic128Rsa15 {
		if minNonce < 16 {
			return 16
		}
		return minNonce
	}
	if minNonce < nonceLength {
		return nonceLength
	}
	return minNonce
}

func (ch *serverSecureChannel) handleCloseSecureChannel(requestid uint32, req *ua.CloseSecureChannelRequest) error {
	return ua.Good
}

// getNextSequenceNumber gets next SequenceNumber in sequence, skipping zero.
func (ch *serverSecureChannel) getNextSequenceNumber() uint32 {
	for {
		old := atomic.LoadUint32(&ch.lastSequenceNumber)
		new := old
		if new == math.MaxUint32 {
			new = 0
		}
		new++
		if atomic.CompareAndSwapUint32(&ch.lastSequenceNumber, old, new) {
			return new
		}
	}
}

// getNextTokenID gets next TokenID in sequence, skipping zero.
func (ch *serverSecureChannel) getNextTokenID() uint32 {
	for {
		old := atomic.LoadUint32(&ch.lastTokenID)
		new := old
		if new == math.MaxUint32 {
			new = 0
		}
		new++
		if atomic.CompareAndSwapUint32(&ch.lastTokenID, old, new) {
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

// Read receives a chunk from the remote endpoint.
func (ch *serverSecureChannel) read(p []byte) (int, error) {
	if ch.conn == nil {
		return 0, ua.BadSecureChannelClosed
	}
	if len(p) < 8 {
		return 0, ua.BadDecodingError
	}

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

// Write sends a chunk to the remote endpoint.
func (ch *serverSecureChannel) write(p []byte) (int, error) {
	return ch.writeWithTimeout(p, defaultWriteTimeout)
}

func (ch *serverSecureChannel) writeWithTimeout(p []byte, timeout time.Duration) (int, error) {
	if ch.IsClosed() || ch.conn == nil {
		return 0, ua.BadSecureChannelClosed
	}
	_ = ch.conn.SetWriteDeadline(time.Now().Add(timeout))
	n, err := ch.conn.Write(p)
	_ = ch.conn.SetWriteDeadline(time.Time{})
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		// A failed/partial UA chunk cannot be retried on this transport. Wake
		// the reader and invalidate its queued Publish requests immediately.
		// Do not acquire the channel lock: Abort can call write while holding it.
		ch.closed.Store(true)
		ch.conn.Close()
	}
	return n, err
}
