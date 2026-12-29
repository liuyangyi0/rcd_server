// Copyright 2021 Converter Systems LLC. All rights reserved.

package server

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"log/slog"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/awcullen/opcua/ua"
	"github.com/google/uuid"
)

func rsaCiphertextBlockSize(key *rsa.PrivateKey) int { return key.Size() }

// FindServers returns the Servers known to a Server or Discovery Server.
func (srv *Server) findServers(ch *serverSecureChannel, requestid uint32, req *ua.FindServersRequest) error {
	srvs := make([]ua.ApplicationDescription, 0, 1)
	for _, s := range []ua.ApplicationDescription{srv.LocalDescription()} {
		if len(req.ServerURIs) > 0 {
			for _, su := range req.ServerURIs {
				if s.ApplicationURI == su {
					srvs = append(srvs, s)
					break
				}
			}
		} else {
			srvs = append(srvs, s)
		}
	}
	err := ch.Write(
		&ua.FindServersResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			Servers: srvs,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// GetEndpoints returns the endpoint descriptions supported by the server.
func (srv *Server) getEndpoints(ch *serverSecureChannel, requestid uint32, req *ua.GetEndpointsRequest) error {
	eps := make([]ua.EndpointDescription, 0, len(srv.Endpoints()))
	for _, ep := range srv.Endpoints() {
		if len(req.ProfileURIs) > 0 {
			for _, pu := range req.ProfileURIs {
				if ep.TransportProfileURI == pu {
					ep.EndpointURL = req.EndpointURL
					eps = append(eps, ep)
					break
				}
			}
		} else {
			ep.EndpointURL = req.EndpointURL
			eps = append(eps, ep)
		}
	}
	err := ch.Write(
		&ua.GetEndpointsResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			Endpoints: eps,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// createSession creates a session.
func (srv *Server) handleCreateSession(ch *serverSecureChannel, requestid uint32, req *ua.CreateSessionRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// check nonce and certificate binding
	if ch.SecurityPolicyURI() != ua.SecurityPolicyURINone {
		if len(req.ClientCertificate) == 0 || !bytes.Equal([]byte(req.ClientCertificate), ch.RemoteCertificate()) {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadSecurityChecksFailed,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
	}
	switch ch.SecurityPolicyURI() {
	case ua.SecurityPolicyURIBasic128Rsa15, ua.SecurityPolicyURIBasic256, ua.SecurityPolicyURIBasic256Sha256,
		ua.SecurityPolicyURIAes128Sha256RsaOaep, ua.SecurityPolicyURIAes256Sha256RsaPss:

		// check client application uri matches one of the client certificate's san.
		valid := false
		if appuri := req.ClientDescription.ApplicationURI; appuri != "" {
			if crts, err := x509.ParseCertificates([]byte(req.ClientCertificate)); err == nil && len(crts) > 0 {
				for _, crturi := range crts[0].URIs {
					if crturi.String() == appuri {
						valid = true
						break
					}
				}
			}
		}
		if !valid {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadCertificateURIInvalid,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
		if len(req.ClientNonce) < int(nonceLength) {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadNonceInvalid,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
	default:
	}
	// create server signature
	var serverSignature ua.SignatureData
	switch ch.SecurityPolicyURI() {
	case ua.SecurityPolicyURIBasic128Rsa15, ua.SecurityPolicyURIBasic256:
		hash := crypto.SHA1.New()
		hash.Write([]byte(req.ClientCertificate))
		hash.Write([]byte(req.ClientNonce))
		hashed := hash.Sum(nil)
		signature, err := rsa.SignPKCS1v15(rand.Reader, srv.localPrivateKey, crypto.SHA1, hashed)
		if err != nil {
			return err
		}
		serverSignature = ua.SignatureData{
			Signature: ua.ByteString(signature),
			Algorithm: ua.RsaSha1Signature,
		}

	case ua.SecurityPolicyURIBasic256Sha256, ua.SecurityPolicyURIAes128Sha256RsaOaep:
		hash := crypto.SHA256.New()
		hash.Write([]byte(req.ClientCertificate))
		hash.Write([]byte(req.ClientNonce))
		hashed := hash.Sum(nil)
		signature, err := rsa.SignPKCS1v15(rand.Reader, srv.localPrivateKey, crypto.SHA256, hashed)
		if err != nil {
			return err
		}
		serverSignature = ua.SignatureData{
			Signature: ua.ByteString(signature),
			Algorithm: ua.RsaSha256Signature,
		}

	case ua.SecurityPolicyURIAes256Sha256RsaPss:
		hash := crypto.SHA256.New()
		hash.Write([]byte(req.ClientCertificate))
		hash.Write([]byte(req.ClientNonce))
		hashed := hash.Sum(nil)
		signature, err := rsa.SignPSS(rand.Reader, srv.localPrivateKey, crypto.SHA256, hashed, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		if err != nil {
			return err
		}
		serverSignature = ua.SignatureData{
			Signature: ua.ByteString(signature),
			Algorithm: ua.RsaPssSha256Signature,
		}

	default:
		serverSignature = ua.SignatureData{}
	}

	sessionName := req.SessionName
	if len(sessionName) == 0 {
		sessionName = req.ClientDescription.ApplicationURI
	}
	sessionTimeout := req.RequestedSessionTimeout
	if math.IsNaN(sessionTimeout) || math.IsInf(sessionTimeout, 0) || sessionTimeout < minSessionTimeout {
		sessionTimeout = minSessionTimeout
	}
	if sessionTimeout > maxSessionTimeout {
		sessionTimeout = maxSessionTimeout
	}
	sessionID := ua.NewNodeIDOpaque(1, ua.ByteString(getNextNonce(15)))
	authToken := ua.NewNodeIDOpaque(0, ua.ByteString(getNextNonce(nonceLength)))
	serverNonce := ua.ByteString(getNextNonce(nonceLength))
	session := NewSession(
		srv,
		sessionID,
		sessionName,
		authToken,
		serverNonce,
		sessionTimeout,
		req.ClientDescription,
		req.ServerURI,
		req.EndpointURL,
		req.ClientCertificate,
		req.MaxResponseMessageSize,
	)
	session.SetRemoteAddress(ch.RemoteAddress())
	session.SetInitialSecurity(ch.SecurityPolicyURI(), ch.SecurityMode())
	err := srv.SessionManager().Add(session)
	if err != nil {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManySessions,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// log.Printf("Created session '%s'.\n", req.SessionName)

	err = ch.Write(
		&ua.CreateSessionResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			SessionID:                  sessionID,
			AuthenticationToken:        authToken,
			RevisedSessionTimeout:      sessionTimeout,
			ServerNonce:                serverNonce,
			ServerCertificate:          ua.ByteString(srv.LocalCertificate()),
			ServerEndpoints:            srv.Endpoints(),
			ServerSoftwareCertificates: nil,
			ServerSignature:            serverSignature,
			MaxRequestMessageSize:      srv.maxMessageSize,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// handleActivateSession activates a session.
func (srv *Server) handleActivateSession(ch *serverSecureChannel, requestid uint32, req *ua.ActivateSessionRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	m := srv.sessionManager
	session, ok := m.Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// Prevent security downgrade and bind secured sessions to the client certificate from CreateSession.
	initialPolicy, initialMode := session.InitialSecurity()
	securedSession := initialPolicy != "" && initialPolicy != ua.SecurityPolicyURINone
	chPolicy := ch.SecurityPolicyURI()
	if securedSession {
		if chPolicy == "" || chPolicy == ua.SecurityPolicyURINone || securityPolicyStrength(chPolicy) < securityPolicyStrength(initialPolicy) {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadSecurityPolicyRejected,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
		if ch.SecurityMode() < initialMode {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadSecurityModeRejected,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
	}

	// verify the client's certificate binding and signature.
	var err error
	if securedSession || chPolicy != ua.SecurityPolicyURINone {
		sessionCert := []byte(session.ClientCertificate())
		var verifyKey *rsa.PublicKey
		if securedSession || len(sessionCert) > 0 {
			if len(sessionCert) == 0 || !bytes.Equal(ch.RemoteCertificate(), sessionCert) {
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
				err := ch.Write(
					&ua.ServiceFault{
						ResponseHeader: ua.ResponseHeader{
							Timestamp:     time.Now(),
							RequestHandle: req.RequestHandle,
							ServiceResult: ua.BadSecurityChecksFailed,
						},
					},
					requestid,
				)
				if err != nil {
					return err
				}
				return nil
			}
			var keyOK bool
			verifyKey, keyOK = parseRSAPublicKey(sessionCert)
			if !keyOK {
				err = ua.BadApplicationSignatureInvalid
			}
		} else {
			verifyKey = ch.RemotePublicKey()
			if verifyKey == nil {
				err = ua.BadApplicationSignatureInvalid
			}
		}
		if err == nil {
			switch chPolicy {
			case ua.SecurityPolicyURIBasic128Rsa15, ua.SecurityPolicyURIBasic256:
				hash := crypto.SHA1.New()
				hash.Write(srv.LocalCertificate())
				hash.Write([]byte(session.SessionNonce()))
				hashed := hash.Sum(nil)
				err = rsa.VerifyPKCS1v15(verifyKey, crypto.SHA1, hashed, []byte(req.ClientSignature.Signature))

			case ua.SecurityPolicyURIBasic256Sha256, ua.SecurityPolicyURIAes128Sha256RsaOaep:
				hash := crypto.SHA256.New()
				hash.Write(srv.LocalCertificate())
				hash.Write([]byte(session.SessionNonce()))
				hashed := hash.Sum(nil)
				err = rsa.VerifyPKCS1v15(verifyKey, crypto.SHA256, hashed, []byte(req.ClientSignature.Signature))

			case ua.SecurityPolicyURIAes256Sha256RsaPss:
				hash := crypto.SHA256.New()
				hash.Write(srv.LocalCertificate())
				hash.Write([]byte(session.SessionNonce()))
				hashed := hash.Sum(nil)
				err = rsa.VerifyPSS(verifyKey, crypto.SHA256, hashed, []byte(req.ClientSignature.Signature), &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})

			default:
				err = ua.BadSecurityPolicyRejected
			}
		}
	}
	if err != nil {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		status := ua.BadApplicationSignatureInvalid
		var code ua.StatusCode
		if errors.As(err, &code) {
			status = code
		}
		err = ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: status,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// validate identity and store
	var userIdentity any
	switch userIdentityToken := req.UserIdentityToken.(type) {
	case ua.IssuedIdentityToken:
		var tokenPolicy *ua.UserTokenPolicy
		for _, t := range ch.LocalEndpoint().UserIdentityTokens {
			if t.TokenType == ua.UserTokenTypeIssuedToken && t.PolicyID == userIdentityToken.PolicyID {
				tokenPolicy = &t
				break
			}
		}
		if tokenPolicy == nil {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadIdentityTokenInvalid,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
		// TODO: validate IssuedIdentity
		userIdentity = ua.IssuedIdentity{TokenData: userIdentityToken.TokenData}

	case ua.X509IdentityToken:
		var tokenPolicy *ua.UserTokenPolicy
		for _, t := range ch.LocalEndpoint().UserIdentityTokens {
			if t.TokenType == ua.UserTokenTypeCertificate && t.PolicyID == userIdentityToken.PolicyID {
				tokenPolicy = &t
				break
			}
		}
		if tokenPolicy == nil {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadIdentityTokenInvalid,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
		secPolicyURI := tokenPolicy.SecurityPolicyURI
		if secPolicyURI == "" {
			secPolicyURI = ch.SecurityPolicyURI()
		}
		userCerts, err := x509.ParseCertificates([]byte(userIdentityToken.CertificateData))
		if err != nil || len(userCerts) == 0 {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadIdentityTokenInvalid,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
		userKey, ok := userCerts[0].PublicKey.(*rsa.PublicKey)
		if !ok {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadIdentityTokenInvalid,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}

		switch secPolicyURI {
		case ua.SecurityPolicyURIBasic128Rsa15, ua.SecurityPolicyURIBasic256:
			hash := crypto.SHA1.New()
			hash.Write(srv.LocalCertificate())
			hash.Write([]byte(session.SessionNonce()))
			hashed := hash.Sum(nil)
			err = rsa.VerifyPKCS1v15(userKey, crypto.SHA1, hashed, []byte(req.UserTokenSignature.Signature))

		case ua.SecurityPolicyURIBasic256Sha256, ua.SecurityPolicyURIAes128Sha256RsaOaep:
			hash := crypto.SHA256.New()
			hash.Write(srv.LocalCertificate())
			hash.Write([]byte(session.SessionNonce()))
			hashed := hash.Sum(nil)
			err = rsa.VerifyPKCS1v15(userKey, crypto.SHA256, hashed, []byte(req.UserTokenSignature.Signature))

		case ua.SecurityPolicyURIAes256Sha256RsaPss:
			hash := crypto.SHA256.New()
			hash.Write(srv.LocalCertificate())
			hash.Write([]byte(session.SessionNonce()))
			hashed := hash.Sum(nil)
			err = rsa.VerifyPSS(userKey, crypto.SHA256, hashed, []byte(req.UserTokenSignature.Signature), &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})

		default:
			err = ua.BadSecurityPolicyRejected
		}
		if err != nil {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			status := ua.BadIdentityTokenRejected
			var code ua.StatusCode
			if errors.As(err, &code) {
				status = code
			}
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: status,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
		userIdentity = ua.X509Identity{Certificate: userIdentityToken.CertificateData}

	case ua.UserNameIdentityToken:
		var tokenPolicy *ua.UserTokenPolicy
		for _, t := range ch.LocalEndpoint().UserIdentityTokens {
			if t.TokenType == ua.UserTokenTypeUserName && t.PolicyID == userIdentityToken.PolicyID {
				tokenPolicy = &t
				break
			}
		}
		if tokenPolicy == nil {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadIdentityTokenInvalid,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
		if userIdentityToken.UserName == "" {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadIdentityTokenInvalid,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
		cipherBytes := []byte(userIdentityToken.Password)
		secPolicyURI := tokenPolicy.SecurityPolicyURI
		if secPolicyURI == "" {
			secPolicyURI = ch.LocalEndpoint().SecurityPolicyURI
		}

		switch secPolicyURI {
		case ua.SecurityPolicyURIBasic128Rsa15:
			if userIdentityToken.EncryptionAlgorithm != ua.RsaV15KeyWrap {
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
				err := ch.Write(
					&ua.ServiceFault{
						ResponseHeader: ua.ResponseHeader{
							Timestamp:     time.Now(),
							RequestHandle: req.RequestHandle,
							ServiceResult: ua.BadIdentityTokenInvalid,
						},
					},
					requestid,
				)
				if err != nil {
					return err
				}
				return nil
			}
			password, status := decryptUserNamePassword(
				srv.localPrivateKey,
				cipherBytes,
				[]byte(session.SessionNonce()),
				func(block []byte) ([]byte, error) {
					return rsa.DecryptPKCS1v15(rand.Reader, srv.localPrivateKey, block)
				},
			)
			if status != ua.Good {
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
				err := ch.Write(
					&ua.ServiceFault{
						ResponseHeader: ua.ResponseHeader{
							Timestamp:     time.Now(),
							RequestHandle: req.RequestHandle,
							ServiceResult: status,
						},
					},
					requestid,
				)
				if err != nil {
					return err
				}
				return nil
			}
			userIdentity = ua.UserNameIdentity{UserName: userIdentityToken.UserName, Password: password}

		case ua.SecurityPolicyURIBasic256, ua.SecurityPolicyURIBasic256Sha256, ua.SecurityPolicyURIAes128Sha256RsaOaep:
			if userIdentityToken.EncryptionAlgorithm != ua.RsaOaepKeyWrap {
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
				err := ch.Write(
					&ua.ServiceFault{
						ResponseHeader: ua.ResponseHeader{
							Timestamp:     time.Now(),
							RequestHandle: req.RequestHandle,
							ServiceResult: ua.BadIdentityTokenInvalid,
						},
					},
					requestid,
				)
				if err != nil {
					return err
				}
				return nil
			}
			password, status := decryptUserNamePassword(
				srv.localPrivateKey,
				cipherBytes,
				[]byte(session.SessionNonce()),
				func(block []byte) ([]byte, error) {
					return rsa.DecryptOAEP(sha1.New(), rand.Reader, srv.localPrivateKey, block, []byte{})
				},
			)
			if status != ua.Good {
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
				err := ch.Write(
					&ua.ServiceFault{
						ResponseHeader: ua.ResponseHeader{
							Timestamp:     time.Now(),
							RequestHandle: req.RequestHandle,
							ServiceResult: status,
						},
					},
					requestid,
				)
				if err != nil {
					return err
				}
				return nil
			}
			userIdentity = ua.UserNameIdentity{UserName: userIdentityToken.UserName, Password: password}

		case ua.SecurityPolicyURIAes256Sha256RsaPss:
			if userIdentityToken.EncryptionAlgorithm != ua.RsaOaepSha256KeyWrap {
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
				err := ch.Write(
					&ua.ServiceFault{
						ResponseHeader: ua.ResponseHeader{
							Timestamp:     time.Now(),
							RequestHandle: req.RequestHandle,
							ServiceResult: ua.BadIdentityTokenInvalid,
						},
					},
					requestid,
				)
				if err != nil {
					return err
				}
				return nil
			}
			password, status := decryptUserNamePassword(
				srv.localPrivateKey,
				cipherBytes,
				[]byte(session.SessionNonce()),
				func(block []byte) ([]byte, error) {
					return rsa.DecryptOAEP(sha256.New(), rand.Reader, srv.localPrivateKey, block, []byte{})
				},
			)
			if status != ua.Good {
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
				atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
				err := ch.Write(
					&ua.ServiceFault{
						ResponseHeader: ua.ResponseHeader{
							Timestamp:     time.Now(),
							RequestHandle: req.RequestHandle,
							ServiceResult: status,
						},
					},
					requestid,
				)
				if err != nil {
					return err
				}
				return nil
			}
			userIdentity = ua.UserNameIdentity{UserName: userIdentityToken.UserName, Password: password}

		default:
			userIdentity = ua.UserNameIdentity{UserName: userIdentityToken.UserName, Password: string(cipherBytes)}

		}

	case ua.AnonymousIdentityToken:
		var tokenPolicy *ua.UserTokenPolicy
		for _, t := range ch.LocalEndpoint().UserIdentityTokens {
			if t.TokenType == ua.UserTokenTypeAnonymous && t.PolicyID == userIdentityToken.PolicyID {
				tokenPolicy = &t
				break
			}
		}
		if tokenPolicy == nil {
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadIdentityTokenInvalid,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
		userIdentity = ua.AnonymousIdentity{}

	}

	// authenticate user
	switch id := userIdentity.(type) {
	case ua.AnonymousIdentity:
		if auth := srv.anonymousIdentityAuthenticator; auth != nil {
			err = auth.AuthenticateAnonymousIdentity(id, session.clientDescription.ApplicationURI, ch.localEndpoint.EndpointURL)
		} else {
			err = ua.BadIdentityTokenRejected
		}

	case ua.UserNameIdentity:
		if auth := srv.userNameIdentityAuthenticator; auth != nil {
			err = auth.AuthenticateUserNameIdentity(id, session.clientDescription.ApplicationURI, session.endpointURL)
		} else {
			err = ua.BadIdentityTokenRejected
		}

	case ua.X509Identity:
		if auth := srv.x509IdentityAuthenticator; auth != nil {
			err = auth.AuthenticateX509Identity(id, session.clientDescription.ApplicationURI, session.endpointURL)
		} else {
			err = ua.BadIdentityTokenRejected
		}

	case ua.IssuedIdentity:
		if auth := srv.issuedIdentityAuthenticator; auth != nil {
			err = auth.AuthenticateIssuedIdentity(id, session.clientDescription.ApplicationURI, session.endpointURL)
		} else {
			err = ua.BadIdentityTokenRejected
		}

	default:
		err = ua.BadIdentityTokenRejected

	}
	if err != nil {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedSessionCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		var status ua.StatusCode
		if !errors.As(err, &status) {
			status = ua.BadIdentityTokenRejected
		}
		err = ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: status,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	newNonce := ua.ByteString(getNextNonce(nonceLength))
	if err := srv.activateSessionBinding(session, ch, userIdentity, newNonce, req.LocaleIDs); err != nil {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedSessionCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	err = ch.Write(
		&ua.ActivateSessionResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			ServerNonce:     newNonce,
			Results:         nil,
			DiagnosticInfos: nil,
		},
		requestid,
	)
	if err != nil {
		return err
	}

	return nil
}

const maxBrowsePathDepth = 32

func parseRSAPublicKey(der []byte) (*rsa.PublicKey, bool) {
	if len(der) == 0 {
		return nil, false
	}
	certs, err := x509.ParseCertificates(der)
	if err != nil || len(certs) == 0 {
		return nil, false
	}
	pub, ok := certs[0].PublicKey.(*rsa.PublicKey)
	return pub, ok && pub != nil
}

func securityPolicyStrength(policyURI string) int {
	switch policyURI {
	case ua.SecurityPolicyURIBasic128Rsa15:
		return 1
	case ua.SecurityPolicyURIBasic256:
		return 2
	case ua.SecurityPolicyURIBasic256Sha256, ua.SecurityPolicyURIAes128Sha256RsaOaep:
		return 3
	case ua.SecurityPolicyURIAes256Sha256RsaPss:
		return 4
	default:
		return 0
	}
}

func (srv *Server) maxMonitoredItemsPerCall() int {
	if srv.serverCapabilities != nil && srv.serverCapabilities.OperationLimits != nil && srv.serverCapabilities.OperationLimits.MaxMonitoredItemsPerCall > 0 {
		return int(srv.serverCapabilities.OperationLimits.MaxMonitoredItemsPerCall)
	}
	return 1000
}

func decryptUserNamePassword(priv *rsa.PrivateKey, cipherBytes []byte, nonce []byte, decrypt func([]byte) ([]byte, error)) (string, ua.StatusCode) {
	if priv == nil {
		return "", ua.BadIdentityTokenRejected
	}
	blockSize := rsaCiphertextBlockSize(priv)
	if blockSize <= 0 || len(cipherBytes) == 0 || len(cipherBytes)%blockSize != 0 {
		return "", ua.BadIdentityTokenRejected
	}
	const maxPasswordLength = 1024
	if len(nonce) == 0 {
		return "", ua.BadIdentityTokenRejected
	}
	maxPlainLen := 4 + maxPasswordLength + len(nonce) + blockSize
	var plainBuf bytes.Buffer
	for offset := 0; offset < len(cipherBytes); offset += blockSize {
		plainText, err := decrypt(cipherBytes[offset : offset+blockSize])
		if err != nil {
			return "", ua.BadIdentityTokenRejected
		}
		plainBuf.Write(plainText)
		if plainBuf.Len() > maxPlainLen {
			return "", ua.BadIdentityTokenRejected
		}
	}
	plain := plainBuf.Bytes()
	if len(plain) < 4 {
		return "", ua.BadIdentityTokenRejected
	}
	plainLength := binary.LittleEndian.Uint32(plain[:4])
	nonceLen := uint32(len(nonce))
	if plainLength < nonceLen || plainLength > maxPasswordLength+nonceLen {
		return "", ua.BadIdentityTokenRejected
	}
	if uint64(len(plain)) < 4+uint64(plainLength) {
		return "", ua.BadIdentityTokenRejected
	}
	payload := plain[4 : 4+plainLength]
	passwordLen := plainLength - nonceLen
	passwordBytes := payload[:passwordLen]
	tokenNonce := payload[passwordLen:]
	if subtle.ConstantTimeCompare(tokenNonce, nonce) != 1 {
		return "", ua.BadIdentityTokenRejected
	}
	return string(passwordBytes), ua.Good
}

// closeSession closes a session.
func (srv *Server) handleCloseSession(ch *serverSecureChannel, requestid uint32, req *ua.CloseSessionRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.sessionManager.Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// delete subscriptions if requested
	if req.DeleteSubscriptions {
		sm := srv.SubscriptionManager()
		for _, s := range sm.GetBySession(session) {
			sm.Delete(s)
			s.Delete()
		}
	}

	// delete session
	srv.sessionManager.Delete(session)

	// log.Printf("Deleted session '%s'.\n", session.SessionName())

	err := ch.Write(
		&ua.CloseSessionResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// handleCancel cancels a request.
func (srv *Server) handleCancel(ch *serverSecureChannel, requestid uint32, req *ua.CancelRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.sessionManager.Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	err := ch.Write(
		&ua.CancelResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// AddNodes adds one or more Nodes into the AddressSpace hierarchy.
// AddReferences adds one or more References to one or more Nodes.
// DeleteNodes deletes one or more Nodes from the AddressSpace.
// DeleteReferences deletes one or more References of a Node.

func (srv *Server) handleBrowse(ch *serverSecureChannel, requestid uint32, req *ua.BrowseRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.browseCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.browseErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.browseErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	if req.View.ViewID != nil {
		m := srv.NamespaceManager()
		n, ok := m.FindNode(req.View.ViewID)
		if !ok {
			atomic.AddUint32(&session.browseErrorCount, 1)
			atomic.AddUint32(&session.errorCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadViewIDUnknown,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
		if n.NodeClass() != ua.NodeClassView {
			atomic.AddUint32(&session.browseErrorCount, 1)
			atomic.AddUint32(&session.errorCount, 1)
			atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadViewIDUnknown,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			return nil
		}
	}

	l := len(req.NodesToBrowse)
	if l == 0 {
		atomic.AddUint32(&session.browseErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxNodesPerBrowse) {
		atomic.AddUint32(&session.browseErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	results := make([]ua.BrowseResult, l)

	// handle requests in parallel using server thread pool.
	wp := srv.WorkerPool()
	wg := sync.WaitGroup{}
	wg.Add(l)

	for ii := 0; ii < l; ii++ {
		i := ii
		wp.Submit(func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("OPC workerpool panic recovered", "service", "Browse", "panic", r)
					results[i] = ua.BrowseResult{StatusCode: ua.BadInternalError}
				}
			}()
			d := req.NodesToBrowse[i]
			if d.BrowseDirection < ua.BrowseDirectionForward || d.BrowseDirection > ua.BrowseDirectionBoth {
				results[i] = ua.BrowseResult{StatusCode: ua.BadBrowseDirectionInvalid}
				return
			}
			m := srv.NamespaceManager()
			node, ok := m.FindNode(d.NodeID)
			if !ok {
				results[i] = ua.BrowseResult{StatusCode: ua.BadNodeIDUnknown}
				return
			}
			rp := node.UserRolePermissions(session.UserIdentity())
			if !IsUserPermitted(rp, ua.PermissionTypeBrowse) {
				results[i] = ua.BrowseResult{StatusCode: ua.BadNodeIDUnknown}
				return
			}
			both := d.BrowseDirection == ua.BrowseDirectionBoth
			isInverse := d.BrowseDirection == ua.BrowseDirectionInverse
			allTypes := d.ReferenceTypeID == nil
			allClasses := d.NodeClassMask == 0
			if !allTypes {
				rt, ok := m.FindNode(d.ReferenceTypeID)
				if !ok {
					results[i] = ua.BrowseResult{StatusCode: ua.BadReferenceTypeIDInvalid}
					return
				}
				if rt.NodeClass() != ua.NodeClassReferenceType {
					results[i] = ua.BrowseResult{StatusCode: ua.BadReferenceTypeIDInvalid}
					return
				}
			}
			refs := node.References()
			rds := make([]ua.ReferenceDescription, 0, len(refs))
			for _, r := range refs {
				if !(both || r.IsInverse == isInverse) {
					continue
				}
				if !(allTypes || d.ReferenceTypeID == r.ReferenceTypeID || (d.IncludeSubtypes && m.IsSubtype(r.ReferenceTypeID, d.ReferenceTypeID))) {
					continue
				}
				t, ok := m.FindNode(ua.ToNodeID(r.TargetID, srv.NamespaceUris()))
				if !ok {
					results[i] = ua.BrowseResult{StatusCode: ua.BadNodeIDUnknown}
					return
				}
				rp2 := t.UserRolePermissions(session.UserIdentity())
				if !IsUserPermitted(rp2, ua.PermissionTypeBrowse) {
					continue
				}
				if !(allClasses || d.NodeClassMask&uint32(t.NodeClass()) != 0) {
					continue
				}
				var rt ua.NodeID
				if d.ResultMask&uint32(ua.BrowseResultMaskReferenceTypeID) != 0 {
					rt = r.ReferenceTypeID
				}
				fo := false
				if d.ResultMask&uint32(ua.BrowseResultMaskIsForward) != 0 {
					fo = !r.IsInverse
				}
				nc := ua.NodeClassUnspecified
				if d.ResultMask&uint32(ua.BrowseResultMaskNodeClass) != 0 {
					nc = t.NodeClass()
				}
				bn := ua.QualifiedName{}
				if d.ResultMask&uint32(ua.BrowseResultMaskBrowseName) != 0 {
					bn = t.BrowseName()
				}
				dn := ua.LocalizedText{}
				if d.ResultMask&uint32(ua.BrowseResultMaskDisplayName) != 0 {
					dn = t.DisplayName()
				}
				var td ua.ExpandedNodeID
				if d.ResultMask&uint32(ua.BrowseResultMaskTypeDefinition) != 0 {
					if nc := t.NodeClass(); nc == ua.NodeClassObject || nc == ua.NodeClassVariable {
						hasTypeDef := ua.ReferenceTypeIDHasTypeDefinition
						for _, tr := range t.References() {
							if hasTypeDef == tr.ReferenceTypeID {
								td = tr.TargetID
								break
							}
						}
					}
				}
				rds = append(rds, ua.ReferenceDescription{
					ReferenceTypeID: rt,
					IsForward:       fo,
					NodeID:          r.TargetID,
					BrowseName:      bn,
					DisplayName:     dn,
					NodeClass:       nc,
					TypeDefinition:  td,
				})
			}

			if max := int(req.RequestedMaxReferencesPerNode); max > 0 && len(rds) > max {
				cp, err := session.addBrowseContinuationPoint(rds[max:], max)
				if err != nil {
					status := ua.BadNoContinuationPoints
					if code, ok := err.(ua.StatusCode); ok {
						status = code
					}
					results[i] = ua.BrowseResult{
						StatusCode: status,
					}
					return
				}
				results[i] = ua.BrowseResult{
					ContinuationPoint: ua.ByteString(cp),
					References:        rds[:max],
				}
				return
			}

			results[i] = ua.BrowseResult{
				References: rds,
			}
		})
	}

	// wait until all tasks are done
	wg.Wait()
	err := ch.Write(
		&ua.BrowseResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHandle,
			},
			Results: results,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

func (srv *Server) handleBrowseNext(ch *serverSecureChannel, requestid uint32, req *ua.BrowseNextRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.browseNextCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.browseNextErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.browseNextErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	l := len(req.ContinuationPoints)
	if l == 0 {
		atomic.AddUint32(&session.browseNextErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxNodesPerBrowse) {
		atomic.AddUint32(&session.browseNextErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	results := make([]ua.BrowseResult, l)

	// handle requests in parallel using server thread pool.
	wp := srv.WorkerPool()
	wg := sync.WaitGroup{}
	wg.Add(l)

	for ii := 0; ii < l; ii++ {
		i := ii
		wp.Submit(func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("OPC workerpool panic recovered", "service", "BrowseNext", "panic", r)
					results[i] = ua.BrowseResult{StatusCode: ua.BadInternalError}
				}
			}()
			cp := req.ContinuationPoints[i]
			if len(cp) == 0 {
				results[i] = ua.BrowseResult{
					StatusCode: ua.Good,
				}
				return
			}
			rds, max, ok := session.removeBrowseContinuationPoint([]byte(cp))
			if !ok {
				results[i] = ua.BrowseResult{
					StatusCode: ua.BadContinuationPointInvalid,
				}
				return
			}
			if req.ReleaseContinuationPoints {
				results[i] = ua.BrowseResult{
					StatusCode: 0,
				}
				return
			}
			if len(rds) > max {
				cp, err := session.addBrowseContinuationPoint(rds[max:], max)
				if err != nil {
					status := ua.BadNoContinuationPoints
					if code, ok := err.(ua.StatusCode); ok {
						status = code
					}
					results[i] = ua.BrowseResult{
						StatusCode: status,
					}
					return
				}
				results[i] = ua.BrowseResult{
					ContinuationPoint: ua.ByteString(cp),
					References:        rds[:max],
				}
				return
			}
			results[i] = ua.BrowseResult{
				References: rds,
			}
		})
	}

	// wait until all tasks are done
	wg.Wait()
	err := ch.Write(
		&ua.BrowseNextResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			Results: results,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

func (srv *Server) handleTranslateBrowsePathsToNodeIds(ch *serverSecureChannel, requestid uint32, req *ua.TranslateBrowsePathsToNodeIDsRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.translateBrowsePathsToNodeIdsCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.translateBrowsePathsToNodeIdsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.translateBrowsePathsToNodeIdsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	l := len(req.BrowsePaths)
	if l == 0 {
		atomic.AddUint32(&session.translateBrowsePathsToNodeIdsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxNodesPerTranslateBrowsePathsToNodeIds) {
		atomic.AddUint32(&session.translateBrowsePathsToNodeIdsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	results := make([]ua.BrowsePathResult, l)

	// handle requests in parallel using server thread pool.
	wp := srv.WorkerPool()
	wg := sync.WaitGroup{}
	wg.Add(l)

	for ii := 0; ii < l; ii++ {
		i := ii
		wp.Submit(func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("OPC workerpool panic recovered", "service", "TranslateBrowsePathsToNodeIds", "panic", r)
					results[i] = ua.BrowsePathResult{StatusCode: ua.BadInternalError, Targets: []ua.BrowsePathTarget{}}
				}
			}()
			d := req.BrowsePaths[i]
			if len(d.RelativePath.Elements) == 0 {
				results[i] = ua.BrowsePathResult{StatusCode: ua.BadNothingToDo, Targets: []ua.BrowsePathTarget{}}
				return
			}
			if len(d.RelativePath.Elements) > maxBrowsePathDepth {
				results[i] = ua.BrowsePathResult{StatusCode: ua.BadTooManyOperations, Targets: []ua.BrowsePathTarget{}}
				return
			}
			for _, element := range d.RelativePath.Elements {
				if element.TargetName.Name == "" {
					results[i] = ua.BrowsePathResult{StatusCode: ua.BadBrowseNameInvalid, Targets: []ua.BrowsePathTarget{}}
					return
				}
			}
			targets, err1 := srv.follow(session.UserIdentity(), d.StartingNode, d.RelativePath.Elements)
			if err1 != nil {
				status := ua.BadNoMatch
				var code ua.StatusCode
				if errors.As(err1, &code) {
					status = code
				}
				results[i] = ua.BrowsePathResult{StatusCode: status, Targets: []ua.BrowsePathTarget{}}
				return
			}
			if targets != nil {
				if len(targets) > 0 {
					results[i] = ua.BrowsePathResult{StatusCode: ua.Good, Targets: targets}
					return
				}
				results[i] = ua.BrowsePathResult{StatusCode: ua.BadNoMatch, Targets: targets}
				return
			}
			results[i] = ua.BrowsePathResult{StatusCode: ua.BadNoMatch, Targets: []ua.BrowsePathTarget{}}
		})
	}

	// wait until all tasks are done
	wg.Wait()
	err := ch.Write(
		&ua.TranslateBrowsePathsToNodeIDsResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			Results: results,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

func (srv *Server) handleRegisterNodes(ch *serverSecureChannel, requestid uint32, req *ua.RegisterNodesRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.registerNodesCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.registerNodesErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.registerNodesErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	l := len(req.NodesToRegister)
	if l == 0 {
		atomic.AddUint32(&session.registerNodesErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxNodesPerRegisterNodes) {
		atomic.AddUint32(&session.registerNodesErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	results := make([]ua.NodeID, l)

	for ii := 0; ii < l; ii++ {
		results[ii] = req.NodesToRegister[ii]
	}

	err := ch.Write(
		&ua.RegisterNodesResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			RegisteredNodeIDs: results,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

func (srv *Server) handleUnregisterNodes(ch *serverSecureChannel, requestid uint32, req *ua.UnregisterNodesRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.unregisterNodesCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.unregisterNodesErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.unregisterNodesErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	l := len(req.NodesToUnregister)
	if l == 0 {
		atomic.AddUint32(&session.unregisterNodesErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxNodesPerRegisterNodes) {
		atomic.AddUint32(&session.unregisterNodesErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	err := ch.Write(
		&ua.UnregisterNodesResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

func (srv *Server) follow(userIdentity any, nodeID ua.NodeID, elements []ua.RelativePathElement) ([]ua.BrowsePathTarget, error) {
	return srv.followDepth(userIdentity, nodeID, elements, 0)
}

func (srv *Server) followDepth(userIdentity any, nodeID ua.NodeID, elements []ua.RelativePathElement, depth int) ([]ua.BrowsePathTarget, error) {
	if len(elements) == 0 {
		return nil, ua.BadNothingToDo
	}
	if depth >= maxBrowsePathDepth || len(elements) > maxBrowsePathDepth {
		return nil, ua.BadTooManyOperations
	}
	if len(elements) == 1 {
		ns, err2 := srv.target(userIdentity, nodeID, elements[0])
		if err2 != nil {
			return nil, err2
		}
		targets := make([]ua.BrowsePathTarget, len(ns))
		for i, n := range ns {
			targets[i] = ua.BrowsePathTarget{TargetID: n, RemainingPathIndex: math.MaxUint32}
		}
		return targets, nil
	}
	e := elements[0]
	ns2, err3 := srv.target(userIdentity, nodeID, e)
	if err3 != nil {
		return nil, err3
	}
	var nextID ua.ExpandedNodeID
	if len(ns2) > 0 {
		nextID = ns2[0]
	}
	nextElements := elements[1:]
	nextNode, ok := srv.NamespaceManager().FindNode(ua.ToNodeID(nextID, srv.NamespaceUris()))
	if ok {
		return srv.followDepth(userIdentity, nextNode.NodeID(), nextElements, depth+1)
	}
	if len(nextElements) == 0 {
		return []ua.BrowsePathTarget{
			{TargetID: nextID, RemainingPathIndex: math.MaxUint32},
		}, nil
	}
	return []ua.BrowsePathTarget{
		{TargetID: nextID, RemainingPathIndex: uint32(len(nextElements))},
	}, nil
}

// target returns a slice of target nodeid's that match the given RelativePathElement
func (srv *Server) target(userIdentity any, nodeID ua.NodeID, element ua.RelativePathElement) ([]ua.ExpandedNodeID, error) {
	referenceTypeID := element.ReferenceTypeID
	includeSubtypes := element.IncludeSubtypes
	isInverse := element.IsInverse
	targetName := element.TargetName
	m := srv.NamespaceManager()
	node, ok := m.FindNode(nodeID)
	if !ok {
		return nil, ua.BadNodeIDUnknown
	}
	if !IsUserPermitted(node.UserRolePermissions(userIdentity), ua.PermissionTypeBrowse) {
		return nil, ua.BadNodeIDUnknown
	}
	refs := node.References()
	targets := make([]ua.ExpandedNodeID, 0, 4)
	for _, r := range refs {
		if !(r.IsInverse == isInverse) {
			continue
		}
		if !(referenceTypeID == nil || r.ReferenceTypeID == referenceTypeID || (includeSubtypes && m.IsSubtype(r.ReferenceTypeID, referenceTypeID))) {
			continue
		}
		t, ok := m.FindNode(ua.ToNodeID(r.TargetID, srv.NamespaceUris()))
		if !ok {
			continue
		}
		if !IsUserPermitted(t.UserRolePermissions(userIdentity), ua.PermissionTypeBrowse) {
			continue
		}
		if !(targetName == t.BrowseName()) {
			continue
		}
		targets = append(targets, r.TargetID)
	}
	if len(targets) == 0 {
		return nil, ua.BadNoMatch
	}
	return targets, nil
}

// Read returns a list of Node attributes.
func (srv *Server) handleRead(ch *serverSecureChannel, requestid uint32, req *ua.ReadRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.readCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.readErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.readErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// check MaxAge
	if req.MaxAge < 0.0 {
		atomic.AddUint32(&session.readErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadMaxAgeInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check TimestampsToReturn
	if req.TimestampsToReturn < ua.TimestampsToReturnSource || req.TimestampsToReturn > ua.TimestampsToReturnNeither {
		atomic.AddUint32(&session.readErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTimestampsToReturnInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check nothing to do
	l := len(req.NodesToRead)
	if l == 0 {
		atomic.AddUint32(&session.readErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxNodesPerRead) {
		atomic.AddUint32(&session.readErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	results := make([]ua.DataValue, l)
	wp := srv.WorkerPool()
	wg := sync.WaitGroup{}
	wg.Add(l)

	for ii := 0; ii < l; ii++ {
		i := ii
		wp.Submit(func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("OPC workerpool panic recovered", "service", "Read", "panic", r)
					results[i] = ua.NewDataValue(nil, ua.BadInternalError, time.Time{}, 0, time.Now(), 0)
				}
			}()
			n := req.NodesToRead[i]
			results[i] = srv.readValue(session, n)
		})
	}

	// wait until all tasks are done
	wg.Wait()
	err := ch.Write(
		&ua.ReadResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHandle,
			},
			Results: selectTimestamps(results, req.TimestampsToReturn),
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// Write sets a list of Node attributes.
func (srv *Server) handleWrite(ch *serverSecureChannel, requestid uint32, req *ua.WriteRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.writeCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.writeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.writeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// check nothing to do
	l := len(req.NodesToWrite)
	if l == 0 {
		atomic.AddUint32(&session.writeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxNodesPerWrite) {
		atomic.AddUint32(&session.writeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	results := make([]ua.StatusCode, l)

	// handle requests in parallel using server thread pool.
	wp := srv.WorkerPool()
	wg := sync.WaitGroup{}
	wg.Add(l)

	for ii := 0; ii < l; ii++ {
		i := ii
		wp.Submit(func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("OPC workerpool panic recovered", "service", "Write", "panic", r)
					results[i] = ua.BadInternalError
				}
			}()
			n := req.NodesToWrite[i]
			results[i] = srv.writeValue(session, n)
		})
	}

	// wait until all tasks are done
	wg.Wait()
	err := ch.Write(
		&ua.WriteResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now().UTC(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			Results: results,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// HistoryRead returns a list of historical values.
func (srv *Server) handleHistoryRead(ch *serverSecureChannel, requestid uint32, req *ua.HistoryReadRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// atomic.AddUint32(&session.readCount, 1)
	// atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		// atomic.AddUint32(&session.readErrorCount, 1)
		// atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		// atomic.AddUint32(&session.readErrorCount, 1)
		// atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// check TimestampsToReturn
	if req.TimestampsToReturn < ua.TimestampsToReturnSource || req.TimestampsToReturn > ua.TimestampsToReturnBoth {
		// atomic.AddUint32(&session.readErrorCount, 1)
		// atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadInvalidTimestampArgument,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check nothing to do
	l := len(req.NodesToRead)
	if l == 0 {
		// atomic.AddUint32(&session.readErrorCount, 1)
		// atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxNodesPerHistoryReadData) {
		// atomic.AddUint32(&session.readErrorCount, 1)
		// atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// check if historian installed
	h := srv.historian
	if h == nil {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadHistoryOperationUnsupported,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	ctx := context.Background()

	switch details := req.HistoryReadDetails.(type) {
	case ua.ReadEventDetails:
		results, status := h.ReadEvent(ctx, req.NodesToRead, details, req.TimestampsToReturn, req.ReleaseContinuationPoints)
		err := ch.Write(
			&ua.HistoryReadResponse{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHeader.RequestHandle,
					ServiceResult: status,
				},
				Results: results,
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil

	case ua.ReadRawModifiedDetails:
		results, status := h.ReadRawModified(ctx, req.NodesToRead, details, req.TimestampsToReturn, req.ReleaseContinuationPoints)
		err := ch.Write(
			&ua.HistoryReadResponse{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHeader.RequestHandle,
					ServiceResult: status,
				},
				Results: results,
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil

	case ua.ReadProcessedDetails:
		results, status := h.ReadProcessed(ctx, req.NodesToRead, details, req.TimestampsToReturn, req.ReleaseContinuationPoints)
		err := ch.Write(
			&ua.HistoryReadResponse{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHeader.RequestHandle,
					ServiceResult: status,
				},
				Results: results,
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil

	case ua.ReadAtTimeDetails:
		results, status := h.ReadAtTime(ctx, req.NodesToRead, details, req.TimestampsToReturn, req.ReleaseContinuationPoints)
		err := ch.Write(
			&ua.HistoryReadResponse{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHeader.RequestHandle,
					ServiceResult: status,
				},
				Results: results,
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
	err := ch.Write(
		&ua.ServiceFault{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHandle,
				ServiceResult: ua.BadHistoryOperationInvalid,
			},
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// readRange returns slice of value specified by IndexRange
func readRange(source ua.DataValue, indexRange string) ua.DataValue {
	if indexRange == "" {
		return source
	}
	ranges := strings.Split(indexRange, ",")
	switch src := source.Value.(type) {
	case string:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		v1 := []rune(src)
		i, j, status := parseBounds(ranges[0], len(v1))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]rune, j-i)
		copy(dst, v1[i:j])
		return ua.NewDataValue(string(dst), source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case ua.ByteString:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		v1 := []byte(src)
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]byte, j-i)
		copy(dst, v1[i:j])
		return ua.NewDataValue(ua.ByteString(dst), source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []bool:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]bool, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []int8:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]int8, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []byte:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]byte, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []int16:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]int16, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []uint16:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]uint16, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []int32:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]int32, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []uint32:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]uint32, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []int64:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]int64, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []uint64:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]uint64, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []float32:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]float32, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []float64:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]float64, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []string:
		if len(ranges) > 2 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]string, j-i)
		copy(dst, src[i:j])
		if len(ranges) > 1 {
			for ii := range dst {
				v1 := []rune(dst[ii])
				i, j, status := parseBounds(ranges[1], len(v1))
				if status.IsBad() {
					return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
				}
				dst2 := make([]rune, j-i)
				copy(dst2, v1[i:j])
				dst[ii] = string(dst2)
			}
		}
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []time.Time:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]time.Time, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []uuid.UUID:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]uuid.UUID, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []ua.ByteString:
		if len(ranges) > 2 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]ua.ByteString, j-i)
		copy(dst, src[i:j])
		if len(ranges) > 1 {
			for ii := range dst {
				i, j, status := parseBounds(ranges[1], len(dst[ii]))
				if status.IsBad() {
					return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
				}
				dst2 := make([]byte, j-i)
				copy(dst2, dst[ii][i:j])
				dst[ii] = ua.ByteString(dst2)
			}
		}
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []ua.XMLElement:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]ua.XMLElement, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []ua.NodeID:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]ua.NodeID, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []ua.ExpandedNodeID:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]ua.ExpandedNodeID, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []ua.StatusCode:
		i, j, status := parseBounds(ranges[0], len(src))
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]ua.StatusCode, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []ua.QualifiedName:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]ua.QualifiedName, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []ua.LocalizedText:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]ua.LocalizedText, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []ua.ExtensionObject:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]ua.ExtensionObject, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []ua.DataValue:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]ua.DataValue, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []ua.Variant:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]ua.Variant, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	case []ua.DiagnosticInfo:
		if len(ranges) > 1 {
			return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NewDataValue(nil, status, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
		}
		dst := make([]ua.DiagnosticInfo, j-i)
		copy(dst, src[i:j])
		return ua.NewDataValue(dst, source.StatusCode, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	default:
		return ua.NewDataValue(nil, ua.BadIndexRangeNoData, source.SourceTimestamp, 0, source.ServerTimestamp, 0)
	}
}

// writeRange sets subset of value specified by IndexRange
func writeRange(source ua.DataValue, value ua.DataValue, indexRange string) (ua.DataValue, ua.StatusCode) {
	if indexRange == "" {
		return ua.NewDataValue(value.Value, value.StatusCode, time.Now(), 0, time.Now(), 0), ua.Good
	}
	ranges := strings.Split(indexRange, ",")
	switch src := source.Value.(type) {
	case string:
		if len(ranges) > 1 {
			return ua.NilDataValue, ua.BadIndexRangeNoData
		}
		v1 := []rune(src)
		i, j, status := parseBounds(ranges[0], len(v1))
		if status.IsBad() {
			return ua.NilDataValue, status
		}
		s2, ok := value.Value.(string)
		if !ok {
			return ua.NilDataValue, ua.BadTypeMismatch
		}
		v2 := []rune(s2)
		if j-i != len(v2) {
			return ua.NilDataValue, ua.BadIndexRangeNoData
		}
		dst := make([]rune, len(v1))
		copy(dst, v1)
		copy(dst[i:j], v2)
		return ua.NewDataValue(string(dst), value.StatusCode, time.Now(), 0, time.Now(), 0), ua.Good
	case ua.ByteString:
		if len(ranges) > 1 {
			return ua.NilDataValue, ua.BadIndexRangeNoData
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NilDataValue, status
		}
		v2, ok := value.Value.(ua.ByteString)
		if !ok {
			return ua.NilDataValue, ua.BadTypeMismatch
		}
		if j-i != len(v2) {
			return ua.NilDataValue, ua.BadIndexRangeNoData
		}
		dst := make([]byte, len(src))
		copy(dst, src)
		copy(dst[i:j], v2)
		return ua.NewDataValue(ua.ByteString(dst), value.StatusCode, time.Now(), 0, time.Now(), 0), ua.Good
	case []bool:
		return writeSliceRange(src, value, ranges, 1)
	case []int8:
		return writeSliceRange(src, value, ranges, 1)
	case []byte:
		return writeSliceRange(src, value, ranges, 1)
	case []int16:
		return writeSliceRange(src, value, ranges, 1)
	case []uint16:
		return writeSliceRange(src, value, ranges, 1)
	case []int32:
		return writeSliceRange(src, value, ranges, 1)
	case []uint32:
		return writeSliceRange(src, value, ranges, 1)
	case []int64:
		return writeSliceRange(src, value, ranges, 1)
	case []uint64:
		return writeSliceRange(src, value, ranges, 1)
	case []float32:
		return writeSliceRange(src, value, ranges, 1)
	case []float64:
		return writeSliceRange(src, value, ranges, 1)
	case []string:
		if len(ranges) > 2 {
			return ua.NilDataValue, ua.BadIndexRangeNoData
		}
		if len(ranges) == 1 {
			return writeSliceRange(src, value, ranges, 1)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NilDataValue, status
		}
		v2, ok := value.Value.([]string)
		if !ok {
			return ua.NilDataValue, ua.BadTypeMismatch
		}
		if j-i != len(v2) {
			return ua.NilDataValue, ua.BadIndexRangeNoData
		}
		dst := make([]string, len(src))
		copy(dst, src)
		for k := range v2 {
			r1 := []rune(dst[i+k])
			i2, j2, subStatus := parseBounds(ranges[1], len(r1))
			if subStatus.IsBad() {
				return ua.NilDataValue, subStatus
			}
			r2 := []rune(v2[k])
			if j2-i2 != len(r2) {
				return ua.NilDataValue, ua.BadIndexRangeNoData
			}
			updated := make([]rune, len(r1))
			copy(updated, r1)
			copy(updated[i2:j2], r2)
			dst[i+k] = string(updated)
		}
		return ua.NewDataValue(dst, value.StatusCode, time.Now(), 0, time.Now(), 0), ua.Good
	case []time.Time:
		return writeSliceRange(src, value, ranges, 1)
	case []uuid.UUID:
		return writeSliceRange(src, value, ranges, 1)
	case []ua.ByteString:
		if len(ranges) > 2 {
			return ua.NilDataValue, ua.BadIndexRangeNoData
		}
		if len(ranges) == 1 {
			return writeSliceRange(src, value, ranges, 1)
		}
		i, j, status := parseBounds(ranges[0], len(src))
		if status.IsBad() {
			return ua.NilDataValue, status
		}
		v2, ok := value.Value.([]ua.ByteString)
		if !ok {
			return ua.NilDataValue, ua.BadTypeMismatch
		}
		if j-i != len(v2) {
			return ua.NilDataValue, ua.BadIndexRangeNoData
		}
		dst := make([]ua.ByteString, len(src))
		copy(dst, src)
		for k := range v2 {
			b1 := dst[i+k]
			i2, j2, subStatus := parseBounds(ranges[1], len(b1))
			if subStatus.IsBad() {
				return ua.NilDataValue, subStatus
			}
			if j2-i2 != len(v2[k]) {
				return ua.NilDataValue, ua.BadIndexRangeNoData
			}
			updated := make([]byte, len(b1))
			copy(updated, b1)
			copy(updated[i2:j2], v2[k])
			dst[i+k] = ua.ByteString(updated)
		}
		return ua.NewDataValue(dst, value.StatusCode, time.Now(), 0, time.Now(), 0), ua.Good
	case []ua.XMLElement:
		return writeSliceRange(src, value, ranges, 1)
	case []ua.NodeID:
		return writeSliceRange(src, value, ranges, 1)
	case []ua.ExpandedNodeID:
		return writeSliceRange(src, value, ranges, 1)
	case []ua.StatusCode:
		return writeSliceRange(src, value, ranges, 1)
	case []ua.QualifiedName:
		return writeSliceRange(src, value, ranges, 1)
	case []ua.LocalizedText:
		return writeSliceRange(src, value, ranges, 1)
	case []ua.ExtensionObject:
		return writeSliceRange(src, value, ranges, 1)
	case []ua.DataValue:
		return writeSliceRange(src, value, ranges, 1)
	case []ua.Variant:
		return writeSliceRange(src, value, ranges, 1)
	case []ua.DiagnosticInfo:
		return writeSliceRange(src, value, ranges, 1)
	default:
		return ua.NilDataValue, ua.BadIndexRangeNoData
	}
}

func writeSliceRange[T any](src []T, value ua.DataValue, ranges []string, maxRanges int) (ua.DataValue, ua.StatusCode) {
	if len(ranges) > maxRanges {
		return ua.NilDataValue, ua.BadIndexRangeNoData
	}
	i, j, status := parseBounds(ranges[0], len(src))
	if status.IsBad() {
		return ua.NilDataValue, status
	}
	v2, ok := value.Value.([]T)
	if !ok {
		return ua.NilDataValue, ua.BadTypeMismatch
	}
	if j-i != len(v2) {
		return ua.NilDataValue, ua.BadIndexRangeNoData
	}
	dst := make([]T, len(src))
	copy(dst, src)
	copy(dst[i:j], v2)
	return ua.NewDataValue(dst, value.StatusCode, time.Now(), 0, time.Now(), 0), ua.Good
}

func parseBounds(s string, length int) (int, int, ua.StatusCode) {
	lo := int64(-1)
	hi := int64(-1)
	len := int64(length)
	var err error

	if len == 0 {
		return -1, -1, ua.BadIndexRangeNoData
	}

	if s == "" {
		return 0, length, ua.Good
	}

	index := strings.Index(s, ":")
	if index != -1 {
		lo, err = strconv.ParseInt(s[:index], 10, 32)
		if err != nil {
			return -1, -1, ua.BadIndexRangeInvalid
		}
		hi, err = strconv.ParseInt(s[index+1:], 10, 32)
		if err != nil {
			return -1, -1, ua.BadIndexRangeInvalid
		}
		if hi < 0 {
			return -1, -1, ua.BadIndexRangeInvalid
		}
		if lo > hi {
			return -1, -1, ua.BadIndexRangeInvalid
		}
	} else {
		lo, err = strconv.ParseInt(s, 10, 32)
		if err != nil {
			return -1, -1, ua.BadIndexRangeInvalid
		}
	}
	if lo < 0 {
		return -1, -1, ua.BadIndexRangeInvalid
	}
	// now check if no data in range
	if lo >= len {
		return -1, -1, ua.BadIndexRangeNoData
	}
	// limit hi
	if hi >= len {
		hi = len - 1
	}
	// adapt to slice style
	if hi == -1 {
		hi = lo
	}
	hi++

	return int(lo), int(hi), ua.Good
}

// selectTimestamps returns new instances of DataValue with only the selected timestamps.
func selectTimestamps(values []ua.DataValue, timestampsToReturn ua.TimestampsToReturn) []ua.DataValue {
	switch timestampsToReturn {
	case ua.TimestampsToReturnSource:
		for i, value := range values {
			values[i] = ua.NewDataValue(value.Value, value.StatusCode, value.SourceTimestamp, 0, time.Time{}, 0)
		}
		return values
	case ua.TimestampsToReturnServer:
		for i, value := range values {
			values[i] = ua.NewDataValue(value.Value, value.StatusCode, time.Time{}, 0, value.ServerTimestamp, 0)
		}
		return values
	case ua.TimestampsToReturnNeither:
		for i, value := range values {
			values[i] = ua.NewDataValue(value.Value, value.StatusCode, time.Time{}, 0, time.Time{}, 0)
		}
		return values
	default:
		return values
	}
}

// Call invokes a list of Methods.
func (srv *Server) handleCall(ch *serverSecureChannel, requestid uint32, req *ua.CallRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.callCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.callErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.callErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	l := len(req.MethodsToCall)
	if l == 0 {
		atomic.AddUint32(&session.callErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxNodesPerMethodCall) {
		atomic.AddUint32(&session.callErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	results := make([]ua.CallMethodResult, l)

	// handle requests in parallel using server thread pool.
	wp := srv.WorkerPool()
	wg := sync.WaitGroup{}
	wg.Add(l)

	for ii := 0; ii < l; ii++ {
		i := ii
		wp.Submit(func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					slog.Error("OPC workerpool panic recovered", "service", "Call", "panic", r)
					results[i] = ua.CallMethodResult{StatusCode: ua.BadInternalError}
				}
			}()
			n := req.MethodsToCall[i]
			m := srv.NamespaceManager()
			n1, ok := m.FindNode(n.ObjectID)
			if !ok {
				results[i] = ua.CallMethodResult{StatusCode: ua.BadNodeIDUnknown}
				return
			}
			rp := n1.UserRolePermissions(session.UserIdentity())
			if !IsUserPermitted(rp, ua.PermissionTypeBrowse) {
				results[i] = ua.CallMethodResult{StatusCode: ua.BadNodeIDUnknown}
				return
			}
			switch n1.(type) {
			case *ObjectNode:
			case *ObjectTypeNode:
			default:
				results[i] = ua.CallMethodResult{StatusCode: ua.BadNodeClassInvalid}
				return
			}
			n2, ok := m.FindNode(n.MethodID)
			if !ok {
				results[i] = ua.CallMethodResult{StatusCode: ua.BadMethodInvalid}
				return
			}
			rp = n2.UserRolePermissions(session.UserIdentity())
			if !IsUserPermitted(rp, ua.PermissionTypeBrowse) {
				results[i] = ua.CallMethodResult{StatusCode: ua.BadMethodInvalid}
				return
			}
			if !srv.methodBelongsToObject(m, n1, n2) {
				results[i] = ua.CallMethodResult{StatusCode: ua.BadMethodInvalid}
				return
			}
			switch n3 := n2.(type) {
			case *MethodNode:
				if !n3.UserExecutable(session.UserIdentity()) {
					results[i] = ua.CallMethodResult{StatusCode: ua.BadUserAccessDenied}
				} else {
					if handler := n3.CallMethodHandler(); handler != nil {
						results[i] = handler(session, n)
					} else {
						results[i] = ua.CallMethodResult{StatusCode: ua.BadNotImplemented}
					}
				}
			default:
				results[i] = ua.CallMethodResult{StatusCode: ua.BadAttributeIDInvalid}
			}
		})
	}

	// wait until all tasks are done
	wg.Wait()
	err := ch.Write(
		&ua.CallResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			Results: results,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

func (srv *Server) methodBelongsToObject(m *NamespaceManager, obj Node, method Node) bool {
	if m == nil || obj == nil || method == nil {
		return false
	}
	nsURIs := srv.NamespaceUris()
	isHasComponent := func(refTypeID ua.NodeID) bool {
		return refTypeID == ua.ReferenceTypeIDHasComponent || m.IsSubtype(refTypeID, ua.ReferenceTypeIDHasComponent)
	}
	hasComponentTo := func(owner Node, targetID ua.NodeID) bool {
		for _, r := range owner.References() {
			if !r.IsInverse && isHasComponent(r.ReferenceTypeID) && ua.ToNodeID(r.TargetID, nsURIs) == targetID {
				return true
			}
		}
		return false
	}
	methodID := method.NodeID()
	objID := obj.NodeID()
	hasComponent := func(owner Node, ownerID ua.NodeID) bool {
		if owner != nil && hasComponentTo(owner, methodID) {
			return true
		}
		for _, r := range method.References() {
			if r.IsInverse && isHasComponent(r.ReferenceTypeID) && ua.ToNodeID(r.TargetID, nsURIs) == ownerID {
				return true
			}
		}
		return false
	}
	if hasComponent(obj, objID) {
		return true
	}
	var typeID ua.NodeID
	switch obj.(type) {
	case *ObjectNode:
		for _, r := range obj.References() {
			if !r.IsInverse && r.ReferenceTypeID == ua.ReferenceTypeIDHasTypeDefinition {
				typeID = ua.ToNodeID(r.TargetID, nsURIs)
				break
			}
		}
	case *ObjectTypeNode:
		typeID = m.FindSuperType(objID)
	}
	visited := make(map[ua.NodeID]struct{}, 8)
	for depth := 0; typeID != nil && depth < maxHierarchyTraversalDepth; depth++ {
		if _, seen := visited[typeID]; seen {
			break
		}
		visited[typeID] = struct{}{}
		typeNode, ok := m.FindNode(typeID)
		if !ok {
			break
		}
		if hasComponent(typeNode, typeID) {
			return true
		}
		typeID = m.FindSuperType(typeID)
	}
	return false
}

func isValidMonitoringMode(mode ua.MonitoringMode) bool {
	return mode >= ua.MonitoringModeDisabled && mode <= ua.MonitoringModeReporting
}

// CreateMonitoredItems creates and adds one or more MonitoredItems to a Subscription.
func (srv *Server) handleCreateMonitoredItems(ch *serverSecureChannel, requestid uint32, req *ua.CreateMonitoredItemsRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.createMonitoredItemsCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.createMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.createMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// get subscription
	sub, ok := srv.SubscriptionManager().Get(req.SubscriptionID)
	if !ok || !sub.belongsToSession(session) {
		atomic.AddUint32(&session.createMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSubscriptionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	sub.resetLifetime()

	if req.TimestampsToReturn < ua.TimestampsToReturnSource || req.TimestampsToReturn > ua.TimestampsToReturnNeither {
		atomic.AddUint32(&session.createMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTimestampsToReturnInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	l := len(req.ItemsToCreate)
	if l == 0 {
		atomic.AddUint32(&session.createMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxMonitoredItemsPerCall) {
		atomic.AddUint32(&session.createMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	results := make([]ua.MonitoredItemCreateResult, l)

	minSupportedSampleRate := srv.ServerCapabilities().MinSupportedSampleRate
	for i, item := range req.ItemsToCreate {
		if !isValidMonitoringMode(item.MonitoringMode) {
			results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadMonitoringModeInvalid}
			continue
		}
		if sc := sub.checkItemCapacity(); sc != ua.Good {
			results[i] = ua.MonitoredItemCreateResult{StatusCode: sc}
			continue
		}
		n, ok := srv.NamespaceManager().FindNode(item.ItemToMonitor.NodeID)
		if !ok {
			results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadNodeIDUnknown}
			continue
		}
		attr := item.ItemToMonitor.AttributeID
		if !n.IsAttributeIDValid(attr) {
			results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadAttributeIDInvalid}
			continue
		}
		switch attr {
		case ua.AttributeIDValue:
			n2, ok := n.(*VariableNode)
			if !ok {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadAttributeIDInvalid}
				continue
			}
			// check AccessLevel
			if (n2.AccessLevel() & ua.AccessLevelsCurrentRead) == 0 {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadNotReadable}
				continue
			}
			if (n2.UserAccessLevel(session.UserIdentity()) & ua.AccessLevelsCurrentRead) == 0 {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadUserAccessDenied}
				continue
			}
			if sc := srv.validateIndexRange(item.ItemToMonitor.IndexRange, n2.DataType(), n2.ValueRank()); sc != ua.Good {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: sc}
				continue
			}
			if item.RequestedParameters.Filter == nil {
				item.RequestedParameters.Filter = ua.DataChangeFilter{Trigger: ua.DataChangeTriggerStatusValue}
			}
			dcf, ok := item.RequestedParameters.Filter.(ua.DataChangeFilter)
			if !ok {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadFilterNotAllowed}
				continue
			}
			if dcf.DeadbandType != uint32(ua.DeadbandTypeNone) {
				destType := srv.NamespaceManager().FindVariantType(n2.DataType())
				switch destType {
				case ua.VariantTypeByte, ua.VariantTypeSByte:
				case ua.VariantTypeInt16, ua.VariantTypeInt32, ua.VariantTypeInt64:
				case ua.VariantTypeUInt16, ua.VariantTypeUInt32, ua.VariantTypeUInt64:
				case ua.VariantTypeFloat, ua.VariantTypeDouble:
				default:
					results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadFilterNotAllowed}
					continue
				}
			}
			mi := NewDataChangeMonitoredItem(sub, n, item.ItemToMonitor, item.MonitoringMode, item.RequestedParameters, req.TimestampsToReturn, minSupportedSampleRate)
			if mi == nil {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadSubscriptionIDInvalid}
				continue
			}
			if sc := sub.appendItemWithStatus(mi); sc != ua.Good {
				mi.Delete()
				results[i] = ua.MonitoredItemCreateResult{StatusCode: sc}
				continue
			}
			results[i] = ua.MonitoredItemCreateResult{
				MonitoredItemID:         mi.ID(),
				RevisedSamplingInterval: mi.SamplingInterval(),
				RevisedQueueSize:        mi.QueueSize(),
			}
			continue
		case ua.AttributeIDEventNotifier:
			n2, ok := n.(*ObjectNode)
			if !ok {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadAttributeIDInvalid}
				continue
			}
			// check EventNotifier
			if (n2.EventNotifier() & ua.EventNotifierSubscribeToEvents) == 0 {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadNotReadable}
				continue
			}
			rp := n2.UserRolePermissions(session.UserIdentity())
			if !IsUserPermitted(rp, ua.PermissionTypeReceiveEvents) {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadUserAccessDenied}
				continue
			}
			ef, ok := item.RequestedParameters.Filter.(ua.EventFilter)
			if !ok {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadFilterNotAllowed}
				continue
			}
			if sc := validateEventFilter(ef); sc != ua.Good {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: sc}
				continue
			}
			mi := NewEventMonitoredItem(sub, n, item.ItemToMonitor, item.MonitoringMode, item.RequestedParameters)
			if mi == nil {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadSubscriptionIDInvalid}
				continue
			}
			if sc := sub.appendItemWithStatus(mi); sc != ua.Good {
				mi.Delete()
				results[i] = ua.MonitoredItemCreateResult{StatusCode: sc}
				continue
			}
			results[i] = ua.MonitoredItemCreateResult{
				MonitoredItemID:         mi.ID(),
				RevisedSamplingInterval: mi.SamplingInterval(),
				RevisedQueueSize:        mi.QueueSize(),
			}
			continue
		default:
			rp := n.UserRolePermissions(session.UserIdentity())
			if !IsUserPermitted(rp, ua.PermissionTypeBrowse) {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadAttributeIDInvalid}
				continue
			}
			if item.RequestedParameters.Filter != nil {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadFilterNotAllowed}
				continue
			}
			mi := NewDataChangeMonitoredItem(sub, n, item.ItemToMonitor, item.MonitoringMode, item.RequestedParameters, req.TimestampsToReturn, minSupportedSampleRate)
			if mi == nil {
				results[i] = ua.MonitoredItemCreateResult{StatusCode: ua.BadSubscriptionIDInvalid}
				continue
			}
			if sc := sub.appendItemWithStatus(mi); sc != ua.Good {
				mi.Delete()
				results[i] = ua.MonitoredItemCreateResult{StatusCode: sc}
				continue
			}
			results[i] = ua.MonitoredItemCreateResult{
				MonitoredItemID:         mi.ID(),
				RevisedSamplingInterval: mi.SamplingInterval(),
				RevisedQueueSize:        mi.QueueSize(),
			}
			continue
		}
	}

	err := ch.Write(
		&ua.CreateMonitoredItemsResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			Results: results,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// ModifyMonitoredItems modifies MonitoredItems of a Subscription.
func (srv *Server) handleModifyMonitoredItems(ch *serverSecureChannel, requestid uint32, req *ua.ModifyMonitoredItemsRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.modifyMonitoredItemsCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.modifyMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.modifyMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// get subscription
	sub, ok := srv.SubscriptionManager().Get(req.SubscriptionID)
	if !ok || sub.sessionId != session.sessionId {
		atomic.AddUint32(&session.modifyMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSubscriptionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	sub.resetLifetime()

	if req.TimestampsToReturn < ua.TimestampsToReturnSource || req.TimestampsToReturn > ua.TimestampsToReturnNeither {
		atomic.AddUint32(&session.modifyMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTimestampsToReturnInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	l := len(req.ItemsToModify)
	if l == 0 {
		atomic.AddUint32(&session.modifyMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxMonitoredItemsPerCall) {
		atomic.AddUint32(&session.modifyMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	results := make([]ua.MonitoredItemModifyResult, l)

	for i, modifyReq := range req.ItemsToModify {
		if item, ok := sub.FindItem(modifyReq.MonitoredItemID); ok {
			attr := item.ItemToMonitor().AttributeID
			switch {
			case attr == ua.AttributeIDValue:
				if modifyReq.RequestedParameters.Filter == nil {
					modifyReq.RequestedParameters.Filter = ua.DataChangeFilter{Trigger: ua.DataChangeTriggerStatusValue}
				}
				dcf, ok := modifyReq.RequestedParameters.Filter.(ua.DataChangeFilter)
				if !ok {
					results[i] = ua.MonitoredItemModifyResult{StatusCode: ua.BadFilterNotAllowed}
					continue
				}
				if dcf.DeadbandType != uint32(ua.DeadbandTypeNone) {
					destType := srv.NamespaceManager().FindVariantType(item.Node().(*VariableNode).DataType())
					switch destType {
					case ua.VariantTypeByte, ua.VariantTypeSByte:
					case ua.VariantTypeInt16, ua.VariantTypeInt32, ua.VariantTypeInt64:
					case ua.VariantTypeUInt16, ua.VariantTypeUInt32, ua.VariantTypeUInt64:
					case ua.VariantTypeFloat, ua.VariantTypeDouble:
					default:
						results[i] = ua.MonitoredItemModifyResult{StatusCode: ua.BadFilterNotAllowed}
						continue
					}
				}
				results[i] = item.Modify(modifyReq)
				continue
			case attr == ua.AttributeIDEventNotifier:
				if modifyReq.RequestedParameters.Filter == nil {
					modifyReq.RequestedParameters.Filter = ua.EventFilter{} // TODO: get EventBase select clause
				}
				ef, ok := modifyReq.RequestedParameters.Filter.(ua.EventFilter)
				if !ok {
					results[i] = ua.MonitoredItemModifyResult{StatusCode: ua.BadFilterNotAllowed}
					continue
				}
				if sc := validateEventFilter(ef); sc != ua.Good {
					results[i] = ua.MonitoredItemModifyResult{StatusCode: sc}
					continue
				}
				results[i] = item.Modify(modifyReq)
				continue
			default:
				if modifyReq.RequestedParameters.Filter != nil {
					results[i] = ua.MonitoredItemModifyResult{StatusCode: ua.BadFilterNotAllowed}
					continue
				}
				results[i] = item.Modify(modifyReq)
				continue
			}
		} else {
			results[i] = ua.MonitoredItemModifyResult{StatusCode: ua.BadMonitoredItemIDInvalid}
		}
	}

	err := ch.Write(
		&ua.ModifyMonitoredItemsResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			Results: results,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// SetMonitoringMode sets the monitoring mode for one or more MonitoredItems of a Subscription.
func (srv *Server) handleSetMonitoringMode(ch *serverSecureChannel, requestid uint32, req *ua.SetMonitoringModeRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.setMonitoringModeCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.setMonitoringModeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.setMonitoringModeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// get subscription
	sub, ok := srv.SubscriptionManager().Get(req.SubscriptionID)
	if !ok || !sub.belongsToSession(session) {
		atomic.AddUint32(&session.setMonitoringModeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSubscriptionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	sub.resetLifetime()

	if !isValidMonitoringMode(req.MonitoringMode) {
		atomic.AddUint32(&session.setMonitoringModeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadMonitoringModeInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	l := len(req.MonitoredItemIDs)
	if l == 0 {
		atomic.AddUint32(&session.setMonitoringModeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxMonitoredItemsPerCall) {
		atomic.AddUint32(&session.setMonitoringModeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	results := make([]ua.StatusCode, l)

	for i, id := range req.MonitoredItemIDs {
		if item, ok := sub.FindItem(id); ok {
			item.SetMonitoringMode(req.MonitoringMode)
			results[i] = ua.Good
		} else {
			results[i] = ua.BadMonitoredItemIDInvalid
		}
	}

	err := ch.Write(
		&ua.SetMonitoringModeResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			Results: results,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// SetTriggering creates and deletes triggering links for a triggering item.
func (srv *Server) handleSetTriggering(ch *serverSecureChannel, requestid uint32, req *ua.SetTriggeringRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.setTriggeringCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.setTriggeringErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.setTriggeringErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// get subscription
	sub, ok := srv.SubscriptionManager().Get(req.SubscriptionID)
	if !ok || !sub.belongsToSession(session) {
		atomic.AddUint32(&session.setTriggeringErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSubscriptionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	sub.resetLifetime()

	if len(req.LinksToRemove) == 0 && len(req.LinksToAdd) == 0 {
		atomic.AddUint32(&session.setTriggeringErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	maxOps := srv.maxMonitoredItemsPerCall()
	if len(req.LinksToRemove) > maxOps || len(req.LinksToAdd) > maxOps || len(req.LinksToRemove)+len(req.LinksToAdd) > maxOps {
		atomic.AddUint32(&session.setTriggeringErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	trigger, ok := sub.FindItem(req.TriggeringItemID)
	if !ok {
		atomic.AddUint32(&session.setTriggeringErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadMonitoredItemIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	removeResults := make([]ua.StatusCode, len(req.LinksToRemove))
	for i, link := range req.LinksToRemove {
		triggered, ok := sub.FindItem(link)
		if !ok {
			removeResults[i] = ua.BadMonitoredItemIDInvalid
			continue
		}
		if trigger.RemoveTriggeredItem(triggered) {
			removeResults[i] = ua.Good
		} else {
			removeResults[i] = ua.BadMonitoredItemIDInvalid
		}
	}

	seenAdd := make(map[uint32]struct{}, len(req.LinksToAdd))
	addResults := make([]ua.StatusCode, len(req.LinksToAdd))
	for i, link := range req.LinksToAdd {
		if link == req.TriggeringItemID {
			addResults[i] = ua.BadMonitoredItemIDInvalid
			continue
		}
		if _, dup := seenAdd[link]; dup {
			addResults[i] = ua.Good
			continue
		}
		triggered, ok := sub.FindItem(link)
		if !ok {
			addResults[i] = ua.BadMonitoredItemIDInvalid
			continue
		}
		if trigger.AddTriggeredItem(triggered) {
			seenAdd[link] = struct{}{}
			addResults[i] = ua.Good
		} else {
			addResults[i] = ua.BadMonitoredItemIDInvalid
		}
	}

	err := ch.Write(
		&ua.SetTriggeringResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			AddResults:    addResults,
			RemoveResults: removeResults,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// DeleteMonitoredItems removes one or more MonitoredItems of a Subscription.
func (srv *Server) handleDeleteMonitoredItems(ch *serverSecureChannel, requestid uint32, req *ua.DeleteMonitoredItemsRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.deleteMonitoredItemsCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.deleteMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.deleteMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// get subscription
	sub, ok := srv.SubscriptionManager().Get(req.SubscriptionID)
	if !ok || !sub.belongsToSession(session) {
		atomic.AddUint32(&session.deleteMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSubscriptionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	sub.resetLifetime()

	l := len(req.MonitoredItemIDs)
	if l == 0 {
		atomic.AddUint32(&session.deleteMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	// check too many operations
	if l > int(srv.serverCapabilities.OperationLimits.MaxMonitoredItemsPerCall) {
		atomic.AddUint32(&session.deleteMonitoredItemsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	results := make([]ua.StatusCode, l)

	for i, id := range req.MonitoredItemIDs {
		if ok := sub.DeleteItem(id); ok {
			results[i] = ua.Good
		} else {
			results[i] = ua.BadMonitoredItemIDInvalid
		}
	}

	err := ch.Write(
		&ua.DeleteMonitoredItemsResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			Results: results,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

func (srv *Server) validateIndexRange(s string, dataType ua.NodeID, rank int32) ua.StatusCode {
	lo := int64(-1)
	hi := int64(-1)
	var err error

	if s == "" {
		return ua.Good
	}

	ranges := strings.Split(s, ",")
	for _, r := range ranges {
		index := strings.Index(r, ":")
		if index != -1 {
			lo, err = strconv.ParseInt(r[:index], 10, 32)
			if err != nil {
				return ua.BadIndexRangeInvalid
			}
			hi, err = strconv.ParseInt(r[index+1:], 10, 32)
			if err != nil {
				return ua.BadIndexRangeInvalid
			}
			if hi < 0 {
				return ua.BadIndexRangeInvalid
			}
			if lo > hi {
				return ua.BadIndexRangeInvalid
			}
		} else {
			lo, err = strconv.ParseInt(r, 10, 32)
			if err != nil {
				return ua.BadIndexRangeInvalid
			}
		}
		if lo < 0 {
			return ua.BadIndexRangeInvalid
		}
	}

	destType := srv.NamespaceManager().FindVariantType(dataType)

	switch rank {
	case ua.ValueRankScalarOrOneDimension:
		diff := len(ranges) - 1
		if !(diff == 0) {
			if !(diff == 1 && (destType == ua.VariantTypeString || destType == ua.VariantTypeByteString)) {
				return ua.BadIndexRangeNoData
			}
		}
	case ua.ValueRankAny:
	case ua.ValueRankScalar:
		if !(len(ranges) == 1 && (destType == ua.VariantTypeString || destType == ua.VariantTypeByteString)) {
			return ua.BadIndexRangeNoData
		}
	case ua.ValueRankOneOrMoreDimensions:
	default:
		diff := len(ranges) - int(rank)
		if !(diff == 0) {
			if !(diff == 1 && (destType == ua.VariantTypeString || destType == ua.VariantTypeByteString)) {
				return ua.BadIndexRangeNoData
			}
		}
	}

	return ua.Good
}

// CreateSubscription creates a Subscription.
func (srv *Server) handleCreateSubscription(ch *serverSecureChannel, requestid uint32, req *ua.CreateSubscriptionRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.createSubscriptionCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.createSubscriptionErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.createSubscriptionErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	sm := srv.SubscriptionManager()
	s := NewSubscription(sm, session, req.RequestedPublishingInterval, req.RequestedLifetimeCount, req.RequestedMaxKeepAliveCount, req.MaxNotificationsPerPublish, req.PublishingEnabled, req.Priority)
	if err := sm.Add(s); err != nil {
		atomic.AddUint32(&session.createSubscriptionErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManySubscriptions,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	s.startPublishing()
	// log.Printf("Created subscription '%d'.\n", s.id)
	revisedPublishingInterval, revisedLifetimeCount, revisedMaxKeepAliveCount := s.responseSettings()

	err := ch.Write(
		&ua.CreateSubscriptionResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			SubscriptionID:            s.id,
			RevisedPublishingInterval: revisedPublishingInterval,
			RevisedLifetimeCount:      revisedLifetimeCount,
			RevisedMaxKeepAliveCount:  revisedMaxKeepAliveCount,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// ModifySubscription modifies a Subscription.
func (srv *Server) handleModifySubscription(ch *serverSecureChannel, requestid uint32, req *ua.ModifySubscriptionRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.modifySubscriptionCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.modifySubscriptionErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.modifySubscriptionErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	// get subscription
	sub, ok := srv.SubscriptionManager().Get(req.SubscriptionID)
	if !ok || sub.sessionId != session.sessionId {
		atomic.AddUint32(&session.modifySubscriptionErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSubscriptionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	sub.Modify(req.RequestedPublishingInterval, req.RequestedLifetimeCount, req.RequestedMaxKeepAliveCount, req.MaxNotificationsPerPublish, req.Priority)
	revisedPublishingInterval, revisedLifetimeCount, revisedMaxKeepAliveCount := sub.responseSettings()

	err := ch.Write(
		&ua.ModifySubscriptionResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			RevisedPublishingInterval: revisedPublishingInterval,
			RevisedLifetimeCount:      revisedLifetimeCount,
			RevisedMaxKeepAliveCount:  revisedMaxKeepAliveCount,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// SetPublishingMode enables sending of Notifications on one or more Subscriptions.
func (srv *Server) handleSetPublishingMode(ch *serverSecureChannel, requestid uint32, req *ua.SetPublishingModeRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.setPublishingModeCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.setPublishingModeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.setPublishingModeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	l := len(req.SubscriptionIDs)
	if l == 0 {
		atomic.AddUint32(&session.setPublishingModeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if l > srv.maxMonitoredItemsPerCall() {
		atomic.AddUint32(&session.setPublishingModeErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	results := make([]ua.StatusCode, l)
	sm := srv.SubscriptionManager()
	for i, id := range req.SubscriptionIDs {
		sub, ok := sm.Get(id)
		if ok && sub.belongsToSession(session) {
			sub.SetPublishingMode(req.PublishingEnabled)
			results[i] = ua.Good
		} else {
			results[i] = ua.BadSubscriptionIDInvalid
		}
	}
	err := ch.Write(
		&ua.SetPublishingModeResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			Results: results,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// TransferSubscriptions transfers a Subscription and its MonitoredItems from one Session to another.

// DeleteSubscriptions deletes one or more Subscriptions.
func (srv *Server) handleDeleteSubscriptions(ch *serverSecureChannel, requestid uint32, req *ua.DeleteSubscriptionsRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.deleteSubscriptionsCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.deleteSubscriptionsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.deleteSubscriptionsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	l := len(req.SubscriptionIDs)
	if l == 0 {
		atomic.AddUint32(&session.deleteSubscriptionsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNothingToDo,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if l > srv.maxMonitoredItemsPerCall() {
		atomic.AddUint32(&session.deleteSubscriptionsErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadTooManyOperations,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	results := make([]ua.StatusCode, l)
	sm := srv.SubscriptionManager()
	for i, id := range req.SubscriptionIDs {
		sub, ok := sm.Get(id)
		if ok && sub.belongsToSession(session) {
			sm.Delete(sub)
			sub.Delete()
			// log.Printf("Deleted subscription '%d'.\n", id)
			results[i] = ua.Good
		} else {
			results[i] = ua.BadSubscriptionIDInvalid
		}
	}
	err := ch.Write(
		&ua.DeleteSubscriptionsResponse{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHeader.RequestHandle,
			},
			Results: results,
		},
		requestid,
	)
	if err != nil {
		return err
	}
	// if no more subscriptions, then drain publishRequests
	if len(sm.GetBySession(session)) == 0 {
		ch, requestid, req, _, ok, err := session.removePublishRequest()
		if err != nil {
			return err
		}

		for ok {
			atomic.AddUint32(&session.publishErrorCount, 1)
			atomic.AddUint32(&session.errorCount, 1)
			err := ch.Write(
				&ua.ServiceFault{
					ResponseHeader: ua.ResponseHeader{
						Timestamp:     time.Now(),
						RequestHandle: req.RequestHandle,
						ServiceResult: ua.BadNoSubscription,
					},
				},
				requestid,
			)
			if err != nil {
				return err
			}
			ch, requestid, req, _, ok, err = session.removePublishRequest()
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// Publish returns a NotificationMessage or a keep-alive Message.
func (srv *Server) handlePublish(ch *serverSecureChannel, requestid uint32, req *ua.PublishRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.publishCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.publishErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.publishErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	sm := srv.SubscriptionManager()

	// process sub ack's
	results := make([]ua.StatusCode, len(req.SubscriptionAcknowledgements))
	for i, sa := range req.SubscriptionAcknowledgements {
		if sub, ok := sm.Get(sa.SubscriptionID); ok && sub.belongsToSession(session) {
			if sub.acknowledge(sa.SequenceNumber) {
				results[i] = ua.Good
			} else {
				results[i] = ua.BadSequenceNumberUnknown
			}
		} else {
			results[i] = ua.BadSubscriptionIDInvalid
		}
	}

	// process status changes
	select {
	case op := <-session.stateChanges:
		// q := s.retransmissionQueue
		// for e := q.Front(); e != nil && q.Len() >= maxRetransmissionQueueLength; e = e.Next() {
		// 	q.Remove(e)
		// }
		// nm := op.message
		// q.PushBack(nm)
		// avail := make([]uint32, 0, 4)
		// for e := q.Front(); e != nil; e = e.Next() {
		// 	if nm, ok := e.Value.(*NotificationMessage); ok {
		// 		avail = append(avail, nm.SequenceNumber)
		// 	}
		// }
		err := ch.Write(
			&ua.PublishResponse{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHeader.RequestHandle,
				},
				SubscriptionID:           op.subscriptionId,
				AvailableSequenceNumbers: []uint32{},
				MoreNotifications:        false,
				NotificationMessage:      op.message,
				Results:                  results,
				DiagnosticInfos:          nil,
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	default:
	}

	subs := sm.GetBySession(session)
	if len(subs) == 0 {
		atomic.AddUint32(&session.publishErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadNoSubscription,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	sort.Slice(subs, func(i, j int) bool {
		return subs[i].priorityValue() > subs[j].priorityValue()
	})

	for _, sub := range subs {
		ok, err := sub.handleLatePublishRequest(ch, requestid, req, results)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}

	err := session.addPublishRequest(ch, requestid, req, results)
	if err == ua.BadSessionClosed || err == ua.BadSecureChannelIDInvalid || err == ua.BadSecureChannelClosed {
		atomic.AddUint32(&session.publishErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		return ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: err.(ua.StatusCode),
				},
			},
			requestid,
		)
	}
	if err != nil {
		return err
	}
	return nil
}

// Republish requests the Server to republish a NotificationMessage from its retransmission queue.
func (srv *Server) handleRepublish(ch *serverSecureChannel, requestid uint32, req *ua.RepublishRequest) error {
	// discovery only?
	if ch.discoveryOnly {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.SecurityRejectedRequestsCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		ch.Abort(ua.BadSecurityPolicyRejected, "")
		return nil
	}
	// get session
	session, ok := srv.SessionManager().Get(req.AuthenticationToken)
	if !ok {
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	atomic.AddUint32(&session.republishCount, 1)
	atomic.AddUint32(&session.requestCount, 1)
	// check channelId
	id := session.SecureChannelId()
	if id == 0 {
		atomic.AddUint32(&session.republishErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		srv.SessionManager().Delete(session)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSessionNotActivated,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}
	if id != ch.ChannelID() {
		atomic.AddUint32(&session.republishErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSecureChannelIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	s, ok := srv.SubscriptionManager().Get(req.SubscriptionID)
	if !ok || !s.belongsToSession(session) {
		atomic.AddUint32(&session.republishErrorCount, 1)
		atomic.AddUint32(&session.errorCount, 1)
		atomic.AddUint32(&srv.serverDiagnosticsSummary.RejectedRequestsCount, 1)
		err := ch.Write(
			&ua.ServiceFault{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHandle,
					ServiceResult: ua.BadSubscriptionIDInvalid,
				},
			},
			requestid,
		)
		if err != nil {
			return err
		}
		return nil
	}

	found, err := s.republish(req.RetransmitSequenceNumber, func(nm ua.NotificationMessage) error {
		return ch.Write(
			&ua.RepublishResponse{
				ResponseHeader: ua.ResponseHeader{
					Timestamp:     time.Now(),
					RequestHandle: req.RequestHeader.RequestHandle,
				},
				NotificationMessage: nm,
			},
			requestid,
		)
	})
	if err != nil {
		return err
	}
	if found {
		return nil
	}
	atomic.AddUint32(&session.republishErrorCount, 1)
	atomic.AddUint32(&session.errorCount, 1)
	err = ch.Write(
		&ua.ServiceFault{
			ResponseHeader: ua.ResponseHeader{
				Timestamp:     time.Now(),
				RequestHandle: req.RequestHandle,
				ServiceResult: ua.BadMessageNotAvailable,
			},
		},
		requestid,
	)
	if err != nil {
		return err
	}
	return nil
}

// WriteValue writes the value of the attribute.
func (srv *Server) writeValue(session *Session, writeValue ua.WriteValue) ua.StatusCode {
	if session == nil {
		return ua.BadUserAccessDenied
	}
	n, ok := srv.NamespaceManager().FindNode(writeValue.NodeID)
	if !ok {
		return ua.BadNodeIDUnknown
	}
	rp := n.UserRolePermissions(session.UserIdentity())
	if !IsUserPermitted(rp, ua.PermissionTypeBrowse) {
		return ua.BadNodeIDUnknown
	}
	switch writeValue.AttributeID {
	case ua.AttributeIDValue:
		switch n1 := n.(type) {
		case *VariableNode:
			// if writeValue.Value.StatusCode != Good || !time.Time.IsZero(writeValue.Value.ServerTimestamp) || !time.Time.IsZero(writeValue.Value.SourceTimestamp) {
			// 	return ua.BadWriteNotSupported
			// }
			if (n1.AccessLevel() & ua.AccessLevelsCurrentWrite) == 0 {
				return ua.BadNotWritable
			}
			if (n1.UserAccessLevel(session.UserIdentity()) & ua.AccessLevelsCurrentWrite) == 0 {
				return ua.BadUserAccessDenied
			}
			// check data type
			destType := srv.NamespaceManager().FindVariantType(n1.DataType())
			destRank := n1.ValueRank()
			// special case convert bytestring to byte array
			if destType == ua.VariantTypeByte && destRank == ua.ValueRankOneDimension {
				if v1, ok := writeValue.Value.Value.(ua.ByteString); ok {
					writeValue.Value.Value = []byte(v1)
				}
			}
			// special case convert byte array to bytestring
			if destType == ua.VariantTypeByteString && destRank == ua.ValueRankScalar {
				if v1, ok := writeValue.Value.Value.([]byte); ok {
					writeValue.Value.Value = ua.ByteString(v1)
				}
			}
			switch v2 := writeValue.Value.Value.(type) {
			case nil:
			case bool:
				if destType != ua.VariantTypeBoolean && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case int8:
				if destType != ua.VariantTypeSByte && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case uint8:
				if destType != ua.VariantTypeByte && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case int16:
				if destType != ua.VariantTypeInt16 && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case uint16:
				if destType != ua.VariantTypeUInt16 && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case int32:
				if destType != ua.VariantTypeInt32 && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case uint32:
				if destType != ua.VariantTypeUInt32 && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case int64:
				if destType != ua.VariantTypeInt64 && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case uint64:
				if destType != ua.VariantTypeUInt64 && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case float32:
				if destType != ua.VariantTypeFloat && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case float64:
				if destType != ua.VariantTypeDouble && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case string:
				if len(v2) > int(srv.serverCapabilities.MaxStringLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeString && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case time.Time:
				if destType != ua.VariantTypeDateTime && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case uuid.UUID:
				if destType != ua.VariantTypeGUID && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case ua.ByteString:
				if len(v2) > int(srv.serverCapabilities.MaxByteStringLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeByteString && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case ua.XMLElement:
				if destType != ua.VariantTypeXMLElement && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case ua.NodeID:
				if destType != ua.VariantTypeNodeID && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case ua.ExpandedNodeID:
				if destType != ua.VariantTypeExpandedNodeID && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case ua.StatusCode:
				if destType != ua.VariantTypeStatusCode && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case ua.QualifiedName:
				if destType != ua.VariantTypeQualifiedName && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case ua.LocalizedText:
				if destType != ua.VariantTypeLocalizedText && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []bool:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeBoolean && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []int8:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeSByte && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []uint8:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeByte && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []int16:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeInt16 && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []uint16:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeUInt16 && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []int32:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeInt32 && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []uint32:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeUInt32 && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []int64:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeInt64 && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []uint64:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeUInt64 && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []float32:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeFloat && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []float64:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeDouble && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []string:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeString && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []time.Time:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeDateTime && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []uuid.UUID:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeGUID && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []ua.ByteString:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeByteString && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []ua.XMLElement:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeXMLElement && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []ua.NodeID:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeNodeID && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []ua.ExpandedNodeID:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeExpandedNodeID && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []ua.StatusCode:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeStatusCode && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []ua.QualifiedName:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeQualifiedName && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []ua.LocalizedText:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeLocalizedText && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []ua.ExtensionObject:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeExtensionObject && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []ua.DataValue:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeDataValue && destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			case []ua.Variant:
				if len(v2) > int(srv.serverCapabilities.MaxArrayLength) {
					return ua.BadOutOfRange
				}
				if destType != ua.VariantTypeVariant {
					return ua.BadTypeMismatch
				}
				if destRank != ua.ValueRankOneDimension && destRank != ua.ValueRankOneOrMoreDimensions && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
					return ua.BadTypeMismatch
				}
			default:
				switch v3 := reflect.ValueOf(v2); v3.Kind() {
				case reflect.Struct:
					// case ua.ExtensionObject:
					if destType != ua.VariantTypeExtensionObject && destType != ua.VariantTypeVariant {
						return ua.BadTypeMismatch
					}
					if destRank != ua.ValueRankScalar && destRank != ua.ValueRankScalarOrOneDimension && destRank != ua.ValueRankAny {
						return ua.BadTypeMismatch
					}
				case reflect.Slice, reflect.Array:
					//TODO: check destType
					if destRank == ua.ValueRankScalar {
						return ua.BadTypeMismatch
					}
				default:
					return ua.BadTypeMismatch
				}

			}

			if f := n1.WriteValueHandler(); f != nil {
				result, status := f(session, writeValue)
				if status == ua.Good && !srv.sessionScopedWriteHandlers {
					n1.SetValue(result)
				}
				return status
			} else {
				result, status := writeRange(n1.Value(), writeValue.Value, writeValue.IndexRange)
				if status == ua.Good {
					n1.SetValue(result)
				}
				return status
			}
		default:
			return ua.BadAttributeIDInvalid
		}
	case ua.AttributeIDHistorizing:
		switch n1 := n.(type) {
		case *VariableNode:
			// check for PermissionTypeWriteHistorizing
			if !IsUserPermitted(rp, ua.PermissionTypeWriteHistorizing) {
				return ua.BadUserAccessDenied
			}
			v, ok := writeValue.Value.Value.(bool)
			if !ok {
				return ua.BadTypeMismatch
			}
			n1.SetHistorizing(v)
			return ua.Good
		default:
			return ua.BadAttributeIDInvalid
		}
	default:
		return ua.BadAttributeIDInvalid
	}
}

// readValue returns the value of the attribute.
func (srv *Server) readValue(session *Session, readValueId ua.ReadValueID) ua.DataValue {
	if session == nil {
		return ua.NewDataValue(nil, ua.BadUserAccessDenied, time.Time{}, 0, time.Now(), 0)
	}
	if readValueId.DataEncoding.Name != "" {
		return ua.NewDataValue(nil, ua.BadDataEncodingInvalid, time.Time{}, 0, time.Now(), 0)
	}
	if readValueId.IndexRange != "" && readValueId.AttributeID != ua.AttributeIDValue {
		return ua.NewDataValue(nil, ua.BadIndexRangeNoData, time.Time{}, 0, time.Now(), 0)
	}
	n, ok := srv.NamespaceManager().FindNode(readValueId.NodeID)
	if !ok {
		return ua.NewDataValue(nil, ua.BadNodeIDUnknown, time.Time{}, 0, time.Now(), 0)
	}
	rp := n.UserRolePermissions(session.UserIdentity())
	if !IsUserPermitted(rp, ua.PermissionTypeBrowse) {
		return ua.NewDataValue(nil, ua.BadNodeIDUnknown, time.Time{}, 0, time.Now(), 0)
	}
	switch readValueId.AttributeID {
	case ua.AttributeIDValue:
		switch n1 := n.(type) {
		case *VariableNode:
			// check the access level for the variable.
			if (n1.AccessLevel() & ua.AccessLevelsCurrentRead) == 0 {
				return ua.NewDataValue(nil, ua.BadNotReadable, time.Time{}, 0, time.Now(), 0)
			}
			if (n1.UserAccessLevel(session.UserIdentity()) & ua.AccessLevelsCurrentRead) == 0 {
				return ua.NewDataValue(nil, ua.BadUserAccessDenied, time.Time{}, 0, time.Now(), 0)
			}
			if f := n1.ReadValueHandler(); f != nil {
				return readRange(f(session, readValueId), readValueId.IndexRange)
			}
			return readRange(n1.Value(), readValueId.IndexRange)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDNodeID:
		return ua.NewDataValue(n.NodeID(), ua.Good, time.Time{}, 0, time.Now(), 0)
	case ua.AttributeIDNodeClass:
		return ua.NewDataValue(int32(n.NodeClass()), ua.Good, time.Time{}, 0, time.Now(), 0)
	case ua.AttributeIDBrowseName:
		return ua.NewDataValue(n.BrowseName(), ua.Good, time.Time{}, 0, time.Now(), 0)
	case ua.AttributeIDDisplayName:
		return ua.NewDataValue(n.DisplayName(), ua.Good, time.Time{}, 0, time.Now(), 0)
	case ua.AttributeIDDescription:
		return ua.NewDataValue(n.Description(), ua.Good, time.Time{}, 0, time.Now(), 0)
	case ua.AttributeIDIsAbstract:
		switch n1 := n.(type) {
		case *DataTypeNode:
			return ua.NewDataValue(n1.IsAbstract(), ua.Good, time.Time{}, 0, time.Now(), 0)
		case *ObjectTypeNode:
			return ua.NewDataValue(n1.IsAbstract(), ua.Good, time.Time{}, 0, time.Now(), 0)
		case *ReferenceTypeNode:
			return ua.NewDataValue(n1.IsAbstract(), ua.Good, time.Time{}, 0, time.Now(), 0)
		case *VariableTypeNode:
			return ua.NewDataValue(n1.IsAbstract(), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDSymmetric:
		switch n1 := n.(type) {
		case *ReferenceTypeNode:
			return ua.NewDataValue(n1.Symmetric(), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDInverseName:
		switch n1 := n.(type) {
		case *ReferenceTypeNode:
			return ua.NewDataValue(n1.InverseName(), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDContainsNoLoops:
		switch n1 := n.(type) {
		case *ViewNode:
			return ua.NewDataValue(n1.ContainsNoLoops(), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDEventNotifier:
		switch n1 := n.(type) {
		case *ObjectNode:
			return ua.NewDataValue(n1.EventNotifier(), ua.Good, time.Time{}, 0, time.Now(), 0)
		case *ViewNode:
			return ua.NewDataValue(n1.EventNotifier(), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDDataType:
		switch n1 := n.(type) {
		case *VariableNode:
			return ua.NewDataValue(n1.DataType(), ua.Good, time.Time{}, 0, time.Now(), 0)
		case *VariableTypeNode:
			return ua.NewDataValue(n1.DataType(), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDValueRank:
		switch n1 := n.(type) {
		case *VariableNode:
			return ua.NewDataValue(n1.ValueRank(), ua.Good, time.Time{}, 0, time.Now(), 0)
		case *VariableTypeNode:
			return ua.NewDataValue(n1.ValueRank(), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDArrayDimensions:
		switch n1 := n.(type) {
		case *VariableNode:
			return ua.NewDataValue(n1.ArrayDimensions(), ua.Good, time.Time{}, 0, time.Now(), 0)
		case *VariableTypeNode:
			return ua.NewDataValue(n1.ArrayDimensions(), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDAccessLevel:
		switch n1 := n.(type) {
		case *VariableNode:
			return ua.NewDataValue(n1.AccessLevel(), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDUserAccessLevel:
		switch n1 := n.(type) {
		case *VariableNode:
			return ua.NewDataValue(n1.UserAccessLevel(session.UserIdentity()), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDMinimumSamplingInterval:
		switch n1 := n.(type) {
		case *VariableNode:
			return ua.NewDataValue(n1.MinimumSamplingInterval(), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDHistorizing:
		switch n1 := n.(type) {
		case *VariableNode:
			return ua.NewDataValue(n1.Historizing(), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDExecutable:
		switch n1 := n.(type) {
		case *MethodNode:
			return ua.NewDataValue(n1.Executable(), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDUserExecutable:
		switch n1 := n.(type) {
		case *MethodNode:
			return ua.NewDataValue(n1.UserExecutable(session.UserIdentity()), ua.Good, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDDataTypeDefinition:
		switch n1 := n.(type) {
		case *DataTypeNode:
			if def := n1.DataTypeDefinition(); def != nil {
				return ua.NewDataValue(def, ua.Good, time.Time{}, 0, time.Now(), 0)
			}
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		default:
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
	case ua.AttributeIDRolePermissions:
		if !IsUserPermitted(rp, ua.PermissionTypeReadRolePermissions) {
			return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
		}
		s1 := n.RolePermissions()
		s2 := make([]ua.ExtensionObject, len(s1))
		for i := range s1 {
			s2[i] = s1[i]
		}
		return ua.NewDataValue(s2, ua.Good, time.Time{}, 0, time.Now(), 0)
	case ua.AttributeIDUserRolePermissions:
		s1 := n.UserRolePermissions(session.UserIdentity())
		s2 := make([]ua.ExtensionObject, len(s1))
		for i := range s1 {
			s2[i] = s1[i]
		}
		return ua.NewDataValue(s2, ua.Good, time.Time{}, 0, time.Now(), 0)
	default:
		return ua.NewDataValue(nil, ua.BadAttributeIDInvalid, time.Time{}, 0, time.Now(), 0)
	}
}
