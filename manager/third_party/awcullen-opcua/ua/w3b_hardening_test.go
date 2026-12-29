package ua

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func generateTestCAAndLeaf(t *testing.T, leafSerial int64) (*x509.Certificate, *ecdsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(leafSerial),
		Subject:      pkix.Name{CommonName: "Test Leaf"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafCert, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}
	return caCert, caKey, leafCert
}

func createSignedCRL(t *testing.T, issuer *x509.Certificate, issuerKey *ecdsa.PrivateKey, number int64, thisUpdate, nextUpdate time.Time, revokedSerials ...int64) (*x509.RevocationList, []byte) {
	t.Helper()
	entries := make([]x509.RevocationListEntry, 0, len(revokedSerials))
	for _, serial := range revokedSerials {
		entries = append(entries, x509.RevocationListEntry{
			SerialNumber:   big.NewInt(serial),
			RevocationTime: thisUpdate,
		})
	}
	tmpl := &x509.RevocationList{
		Number:                    big.NewInt(number),
		ThisUpdate:                thisUpdate,
		NextUpdate:                nextUpdate,
		RevokedCertificateEntries: entries,
	}
	der, err := x509.CreateRevocationList(rand.Reader, tmpl, issuer, issuerKey)
	if err != nil {
		t.Fatal(err)
	}
	crl, err := x509.ParseRevocationList(der)
	if err != nil {
		t.Fatal(err)
	}
	return crl, der
}

func TestReadCertificatesAndCRLsSkipSubdirsAndMalformedFiles(t *testing.T) {
	caCert, caKey, _ := generateTestCAAndLeaf(t, 42)
	_, crlDER := createSignedCRL(t, caCert, caKey, 1, time.Now().Add(-time.Minute), time.Now().Add(time.Hour), 42)

	certDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(certDir, "nested-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, "corrupt.pem"), []byte("not a valid certificate"), 0o644); err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caCert.Raw})
	if err := os.WriteFile(filepath.Join(certDir, "ca.pem"), certPEM, 0o644); err != nil {
		t.Fatal(err)
	}

	certs, err := readCertificates(certDir)
	if err != nil {
		t.Fatalf("readCertificates(dir with subdir & corrupt file) err = %v", err)
	}
	if len(certs) != 1 || !certs[0].Equal(caCert) {
		t.Fatalf("readCertificates returned %d certs, want 1 matching CA cert", len(certs))
	}

	// Comma-separated list containing a missing path and a valid cert file must still load the valid file.
	commaCerts, err := readCertificates(filepath.Join(certDir, "missing.pem") + "," + filepath.Join(certDir, "ca.pem"))
	if err != nil {
		t.Fatalf("readCertificates(comma list) err = %v", err)
	}
	if len(commaCerts) != 1 || !commaCerts[0].Equal(caCert) {
		t.Fatalf("readCertificates(comma list) returned %d certs, want 1", len(commaCerts))
	}

	crlDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(crlDir, "nested-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(crlDir, "corrupt.crl"), []byte("not a crl"), 0o644); err != nil {
		t.Fatal(err)
	}
	crlPEM := pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: crlDER})
	if err := os.WriteFile(filepath.Join(crlDir, "ca.crl"), crlPEM, 0o644); err != nil {
		t.Fatal(err)
	}

	crls, err := readRevocationLists(crlDir)
	if err != nil {
		t.Fatalf("readRevocationLists(dir with subdir & corrupt file) err = %v", err)
	}
	if len(crls) != 1 {
		t.Fatalf("readRevocationLists returned %d CRLs, want 1", len(crls))
	}
}

func TestCheckRevocationChecksAllValidCRLsAndHandlesZeroNextUpdate(t *testing.T) {
	caCert, caKey, leafCert := generateTestCAAndLeaf(t, 42)
	chain := []*x509.Certificate{leafCert, caCert}
	now := time.Now()

	t.Run("does not stop at first unexpired CRL for same issuer", func(t *testing.T) {
		olderUnexpired, _ := createSignedCRL(t, caCert, caKey, 1, now.Add(-10*time.Minute), now.Add(time.Hour))
		newerRevoking, _ := createSignedCRL(t, caCert, caKey, 2, now.Add(-time.Minute), now.Add(2*time.Hour), 42)

		err := checkRevocation(chain, 0, []*x509.RevocationList{olderUnexpired, newerRevoking}, false)
		if err != BadCertificateRevoked {
			t.Fatalf("checkRevocation() = %v, want %s", err, BadCertificateRevoked)
		}
	})

	t.Run("zero NextUpdate CRL is treated as valid rather than expired", func(t *testing.T) {
		validCRL, _ := createSignedCRL(t, caCert, caKey, 3, now.Add(-time.Minute), now.Add(time.Hour))
		copyCRL := *validCRL
		copyCRL.NextUpdate = time.Time{}
		if err := checkRevocation(chain, 0, []*x509.RevocationList{&copyCRL}, false); err != nil {
			t.Fatalf("checkRevocation(zero NextUpdate, unrevoked) = %v, want nil", err)
		}

		revokingCRL, _ := createSignedCRL(t, caCert, caKey, 4, now.Add(-time.Minute), now.Add(time.Hour), 42)
		copyRev := *revokingCRL
		copyRev.NextUpdate = time.Time{}
		if err := checkRevocation(chain, 0, []*x509.RevocationList{&copyRev}, false); err != BadCertificateRevoked {
			t.Fatalf("checkRevocation(zero NextUpdate, revoked) = %v, want %s", err, BadCertificateRevoked)
		}
	})

	t.Run("expired CRL is ignored and yields revocation unknown", func(t *testing.T) {
		expired, _ := createSignedCRL(t, caCert, caKey, 5, now.Add(-2*time.Hour), now.Add(-time.Hour))
		if err := checkRevocation(chain, 0, []*x509.RevocationList{expired}, false); err != BadCertificateRevocationUnknown {
			t.Fatalf("checkRevocation(expired CRL) = %v, want %s", err, BadCertificateRevocationUnknown)
		}
	})

	t.Run("future ThisUpdate CRL is ignored", func(t *testing.T) {
		futureCRL, _ := createSignedCRL(t, caCert, caKey, 6, now.Add(time.Hour), now.Add(2*time.Hour), 42)
		if err := checkRevocation(chain, 0, []*x509.RevocationList{futureCRL}, false); err != BadCertificateRevocationUnknown {
			t.Fatalf("checkRevocation(future ThisUpdate) = %v, want %s", err, BadCertificateRevocationUnknown)
		}
	})

	t.Run("issuer without KeyUsageCRLSign cannot validate CRL", func(t *testing.T) {
		noCRLCA := *caCert
		noCRLCA.KeyUsage = x509.KeyUsageCertSign
		validCRL, _ := createSignedCRL(t, caCert, caKey, 7, now.Add(-time.Minute), now.Add(time.Hour))
		if err := checkRevocation([]*x509.Certificate{leafCert, &noCRLCA}, 0, []*x509.RevocationList{validCRL}, false); err != BadCertificateRevocationUnknown {
			t.Fatalf("checkRevocation(missing KeyUsageCRLSign) = %v, want %s", err, BadCertificateRevocationUnknown)
		}
	})
}

func TestValidateCertificateRejectedCapAndApplicationURISAN(t *testing.T) {
	rejectedDir := t.TempDir()
	for i := 0; i < maxRejectedCertificateFiles+15; i++ {
		writeRejectedCertificate(rejectedDir, []byte(fmt.Sprintf("fake-cert-%d", i)))
	}
	entries, err := os.ReadDir(rejectedDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != maxRejectedCertificateFiles {
		t.Fatalf("rejected cert files = %d, want cap %d", len(entries), maxRejectedCertificateFiles)
	}

	// Build a self-signed trusted leaf with and without ApplicationURI SAN.
	makeSelfSigned := func(t *testing.T, appURI string) (*x509.Certificate, string) {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: "localhost"},
			DNSNames:              []string{"localhost"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		if appURI != "" {
			u, parseErr := url.Parse(appURI)
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			tmpl.URIs = []*url.URL{u}
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		trustDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(trustDir, "trusted.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
			t.Fatal(err)
		}
		return cert, trustDir
	}

	noURICert, noURITrust := makeSelfSigned(t, "")
	if err := ValidateCertificate([]*x509.Certificate{noURICert}, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, "", noURITrust, "", "", "", "", true, false, false, true); err != BadCertificateURIInvalid {
		t.Fatalf("missing ApplicationURI SAN err = %v, want %s", err, BadCertificateURIInvalid)
	}

	uriCert, uriTrust := makeSelfSigned(t, "urn:rcd:server")
	if err := ValidateCertificateWithApplicationURI([]*x509.Certificate{uriCert}, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, "localhost", "urn:rcd:other", uriTrust, "", "", "", "", false, false, false, true); err != BadCertificateURIInvalid {
		t.Fatalf("mismatched ApplicationURI SAN err = %v, want %s", err, BadCertificateURIInvalid)
	}
	if err := ValidateCertificateWithApplicationURI([]*x509.Certificate{uriCert}, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, "localhost", "urn:rcd:server", uriTrust, "", "", "", "", false, false, false, true); err != nil {
		t.Fatalf("matching ApplicationURI SAN err = %v, want nil", err)
	}
}

func TestWriteExpandedNodeIDPreservesFlagsForNilNodeID(t *testing.T) {
	cases := []ExpandedNodeID{
		{NodeID: nil, NamespaceURI: "urn:example:ns", ServerIndex: 3},
		{NodeID: nil, NamespaceURI: "urn:example:ns", ServerIndex: 0},
		{NodeID: nil, NamespaceURI: "", ServerIndex: 7},
		{NodeID: nil, NamespaceURI: "", ServerIndex: 0},
	}
	for _, want := range cases {
		var buf bytes.Buffer
		enc := NewBinaryEncoder(&buf, NewEncodingContext())
		if err := enc.WriteExpandedNodeID(want); err != nil {
			t.Fatalf("WriteExpandedNodeID(%+v) err = %v", want, err)
		}
		dec := NewBinaryDecoder(&buf, NewEncodingContext())
		var got ExpandedNodeID
		if err := dec.ReadExpandedNodeID(&got); err != nil {
			t.Fatalf("ReadExpandedNodeID(%+v) err = %v", want, err)
		}
		if got != want {
			t.Fatalf("round-trip ExpandedNodeID = %+v, want %+v", got, want)
		}
		if buf.Len() != 0 {
			t.Fatalf("unexpected %d trailing bytes after ReadExpandedNodeID(%+v)", buf.Len(), want)
		}
	}
}

func TestWriteExtensionObjectNilEncodingContextDoesNotPanic(t *testing.T) {
	var buf bytes.Buffer
	enc := NewBinaryEncoder(&buf, nil)
	want := ReadValueID{
		NodeID:      NewNodeIDNumeric(0, 2258),
		AttributeID: AttributeIDValue,
	}
	if err := enc.WriteExtensionObject(want); err != nil {
		t.Fatalf("WriteExtensionObject(nil ec) err = %v", err)
	}
	dec := NewBinaryDecoder(&buf, NewEncodingContext())
	var got ExtensionObject
	if err := dec.ReadExtensionObject(&got); err != nil {
		t.Fatalf("ReadExtensionObject err = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded ExtensionObject = %#v, want %#v", got, want)
	}
}

func TestWriteVariantValidatesRectangularMatrices(t *testing.T) {
	invalid := []struct {
		name  string
		value Variant
	}{
		{name: "jagged 2D", value: [][]int32{{1, 2}, {3}}},
		{name: "jagged 3D inner", value: [][][]int32{{{1, 2}}, {{3}}}},
		{name: "jagged 3D middle", value: [][][]int32{{{1}, {2}}, {{3}}}},
		{name: "degenerate 2D empty rows", value: [][]int32{{}, {}}},
		{name: "degenerate 3D empty plane", value: [][][]int32{{}, {}}},
		{name: "degenerate 3D empty row", value: [][][]int32{{{}}}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			enc := NewBinaryEncoder(&buf, NewEncodingContext())
			if err := enc.WriteVariant(tc.value); err != BadEncodingError {
				t.Fatalf("WriteVariant(%s) err = %v, want %s", tc.name, err, BadEncodingError)
			}
			if buf.Len() != 0 {
				t.Fatalf("WriteVariant(%s) wrote %d partial bytes on error", tc.name, buf.Len())
			}
		})
	}

	valid := []Variant{
		[][]int32{},
		[][][]int32{},
		[][]int32{{1, 2}, {3, 4}},
		[][][]int32{{{1, 2}, {3, 4}}, {{5, 6}, {7, 8}}},
	}
	for _, want := range valid {
		var buf bytes.Buffer
		enc := NewBinaryEncoder(&buf, NewEncodingContext())
		if err := enc.WriteVariant(want); err != nil {
			t.Fatalf("WriteVariant(%#v) err = %v", want, err)
		}
		dec := NewBinaryDecoder(&buf, NewEncodingContext())
		var got Variant
		if err := dec.ReadVariant(&got); err != nil {
			t.Fatalf("ReadVariant(%#v) err = %v", want, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("matrix round-trip = %#v, want %#v", got, want)
		}
	}
}
