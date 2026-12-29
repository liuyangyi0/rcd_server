package ua

import (
	"bytes"
	"crypto/sha1"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pkg/errors"
)

const maxRejectedCertificateFiles = 100

// ValidateCertificate validates the leaf certificate.
func ValidateCertificate(certificates []*x509.Certificate, keyUsages []x509.ExtKeyUsage, hostname, trustedPath, trustedCRLPath, issuersPath, issuersCRLPath, rejectedCertsPath string,
	suppressCertificateHostNameInvalid, suppressCertificateTimeInvalid, suppressCertificateChainIncomplete, suppressCertificateRevocationUnknown bool) error {
	return ValidateCertificateWithApplicationURI(certificates, keyUsages, hostname, "", trustedPath, trustedCRLPath, issuersPath, issuersCRLPath, rejectedCertsPath,
		suppressCertificateHostNameInvalid, suppressCertificateTimeInvalid, suppressCertificateChainIncomplete, suppressCertificateRevocationUnknown)
}

// ValidateCertificateWithApplicationURI validates the leaf certificate and,
// when chain verification is active, enforces the OPC UA ApplicationURI SAN.
func ValidateCertificateWithApplicationURI(certificates []*x509.Certificate, keyUsages []x509.ExtKeyUsage, hostname, applicationURI, trustedPath, trustedCRLPath, issuersPath, issuersCRLPath, rejectedCertsPath string,
	suppressCertificateHostNameInvalid, suppressCertificateTimeInvalid, suppressCertificateChainIncomplete, suppressCertificateRevocationUnknown bool) error {
	if len(certificates) == 0 {
		return BadCertificateInvalid
	}
	if len(keyUsages) == 0 {
		keyUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}
	certificate := certificates[0]
	certificates = certificates[1:]

	intermediates := x509.NewCertPool()
	roots := x509.NewCertPool()
	trusted := []*x509.Certificate{}
	crls := []*x509.RevocationList{}

	for _, crt := range certificates {
		if isSelfSigned(crt) {
			roots.AddCert(crt)
		} else {
			intermediates.AddCert(crt)
		}
	}

	if crts, err := readCertificates(issuersPath); err == nil {
		for _, crt := range crts {
			if isSelfSigned(crt) {
				roots.AddCert(crt)
			} else {
				intermediates.AddCert(crt)
			}
		}
	}

	if lists, err := readRevocationLists(issuersCRLPath); err == nil {
		crls = append(crls, lists...)
	}

	if crts, err := readCertificates(trustedPath); err == nil {
		trusted = crts
		for _, crt := range crts {
			if isSelfSigned(crt) {
				roots.AddCert(crt)
			} else {
				intermediates.AddCert(crt)
			}
		}
	}

	if lists, err := readRevocationLists(trustedCRLPath); err == nil {
		crls = append(crls, lists...)
	}

	opts := x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     keyUsages,
		DNSName:       hostname,
	}

	if suppressCertificateHostNameInvalid {
		opts.DNSName = ""
	}

	if suppressCertificateTimeInvalid {
		opts.CurrentTime = certificate.NotBefore
	}

	if suppressCertificateChainIncomplete {
		if opts.Roots == nil {
			opts.Roots = x509.NewCertPool()
		}
		opts.Roots.AddCert(certificate)
		trusted = append(trusted, certificate)
	}

	// build chain
	chains, err := certificate.Verify(opts)
	switch se := err.(type) {
	case x509.CertificateInvalidError:
		switch se.Reason {
		case x509.Expired:
			// this is just to pass test 033 of Security Certificate Validation
			// UnknownAuthorityErrors should have priority over CertificateInvalidErrors
			opts.CurrentTime = certificate.NotBefore
			if _, err1 := certificate.Verify(opts); err1 == nil {
				err = BadCertificateTimeInvalid
			} else {
				err = BadSecurityChecksFailed
			}
		case x509.IncompatibleUsage:
			err = BadCertificateUseNotAllowed
		default:
			err = BadSecurityChecksFailed
		}
	case x509.HostnameError:
		err = BadCertificateHostNameInvalid
	case x509.UnknownAuthorityError:
		err = BadSecurityChecksFailed
	}

	if err == nil {
		for _, chain := range chains {
			chainMemberTrusted := false
			for j, c := range chain {

				//LogInfo.Printf("[%d][%d] %s", i, j, c.Subject.String())

				// check signature if self-signed (otherwise the signatures are checked when building chain?)
				if isSelfSigned(c) {
					err2 := c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature)
					if err2 != nil {
						err = BadSecurityChecksFailed
						break
					}
				}

				// check security policy

				// check trust list
				if !chainMemberTrusted {
				outer:
					for _, c2 := range chain {
						for _, c3 := range trusted {
							if c2.Equal(c3) {
								chainMemberTrusted = true
								break outer
							}
						}
					}
				}
				if !chainMemberTrusted {
					err = BadSecurityChecksFailed
					break
				}

				// check validity period

				// check hostname

				// check URI when certificate verification is enforced (not InsecureSkipVerify)
				if j == 0 && !suppressCertificateChainIncomplete {
					uriValid := false
					for _, uri := range c.URIs {
						if uri == nil {
							continue
						}
						u := strings.TrimSpace(uri.String())
						if u == "" {
							continue
						}
						if applicationURI == "" || u == applicationURI {
							uriValid = true
							break
						}
					}
					if !uriValid {
						err = BadCertificateURIInvalid
						break
					}
				}

				// check certificate usage
				useValid := false
				if j == 0 { // is leaf
				outer2:
					for _, eku := range c.ExtKeyUsage {
						for _, ku := range keyUsages {
							if eku == ku {
								useValid = true
								break outer2
							}
						}
					}
					if !useValid {
						err = BadCertificateUseNotAllowed
						break
					}
				} else {
					if c.KeyUsage&x509.KeyUsageCertSign == x509.KeyUsageCertSign {
						useValid = true
					}
					if !useValid {
						err = BadCertificateIssuerUseNotAllowed
						break
					}
				}

				// find issuer revocation list, check revocation
				err = checkRevocation(chain, j, crls, suppressCertificateRevocationUnknown)
				if err != nil {
					if err == BadCertificateRevoked || err == BadCertificateIssuerRevoked {
						err = BadSecurityChecksFailed
					}
					break
				}
			}

			// this chain passed all checks
			if err == nil {
				break // no need to validate next chain
			}
		}
	}
	if err != nil {
		// log.Printf("Error verifying remote certificate. %s\n", err)
		writeRejectedCertificate(rejectedCertsPath, certificate.Raw)
		return err
	}
	return nil
}

func writeRejectedCertificate(rejectedCertsPath string, rawCert []byte) {
	if len(rejectedCertsPath) == 0 || len(rawCert) == 0 {
		return
	}
	if err := os.MkdirAll(rejectedCertsPath, os.ModeDir|0o755); err != nil {
		return
	}
	thumbprint := sha1.Sum(rawCert)
	target := filepath.Join(rejectedCertsPath, fmt.Sprintf("%x.crt", thumbprint))
	if _, err := os.Stat(target); err == nil {
		return
	}
	entries, err := os.ReadDir(rejectedCertsPath)
	if err != nil {
		return
	}
	fileCount := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			fileCount++
			if fileCount >= maxRejectedCertificateFiles {
				return
			}
		}
	}
	block := &pem.Block{Type: "CERTIFICATE", Bytes: rawCert}
	if f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644); err == nil {
		_ = pem.Encode(f, block)
		_ = f.Close()
	}
}

// readCertificates reads certificates from path.
// Path may be to a file, comma-separated list of files, or directory.
func readCertificates(path string) ([]*x509.Certificate, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	files := make([]string, 0, 16)
	if strings.Contains(path, ",") {
		for _, part := range strings.Split(path, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			if stat, statErr := os.Stat(trimmed); statErr == nil && stat.IsDir() {
				continue
			}
			files = append(files, trimmed)
		}
	} else {
		fi, err := os.Stat(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if fi != nil && fi.IsDir() {
			fis, err := os.ReadDir(path)
			if err != nil {
				return nil, err
			}
			for _, entry := range fis {
				if entry.IsDir() {
					continue
				}
				files = append(files, filepath.Join(path, entry.Name()))
			}
		} else {
			files = append(files, strings.TrimSpace(path))
		}
	}
	list := make([]*x509.Certificate, 0, 16)
	for _, f := range files {
		buf, err := os.ReadFile(f)
		if err != nil {
			log.Printf("Skipping unreadable certificate file %q: %v\n", f, err)
			continue
		}
		for len(buf) > 0 {
			var block *pem.Block
			block, buf = pem.Decode(buf)
			if block == nil {
				if crts, err := x509.ParseCertificates(buf); err == nil {
					list = append(list, crts...)
				}
				break
			}
			if block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
				continue
			}
			if crt, err := x509.ParseCertificate(block.Bytes); err == nil {
				list = append(list, crt)
			}
		}
	}
	return list, nil
}

// readRevocationLists reads certificate revocation lists from path.
// Path may be to a file, comma-separated list of files, or directory.
func readRevocationLists(path string) ([]*x509.RevocationList, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	files := make([]string, 0, 16)
	if strings.Contains(path, ",") {
		for _, part := range strings.Split(path, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			if stat, statErr := os.Stat(trimmed); statErr == nil && stat.IsDir() {
				continue
			}
			files = append(files, trimmed)
		}
	} else {
		fi, err := os.Stat(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if fi != nil && fi.IsDir() {
			fis, err := os.ReadDir(path)
			if err != nil {
				return nil, err
			}
			for _, entry := range fis {
				if entry.IsDir() {
					continue
				}
				files = append(files, filepath.Join(path, entry.Name()))
			}
		} else {
			files = append(files, strings.TrimSpace(path))
		}
	}
	list := make([]*x509.RevocationList, 0, 16)
	for _, f := range files {
		buf, err := os.ReadFile(f)
		if err != nil {
			log.Printf("Skipping unreadable CRL file %q: %v\n", f, err)
			continue
		}
		for len(buf) > 0 {
			var block *pem.Block
			block, buf = pem.Decode(buf)
			if block == nil {
				if crl, err := x509.ParseRevocationList(buf); err == nil {
					list = append(list, crl)
				}
				break
			}
			if block.Type != "X509 CRL" || len(block.Headers) != 0 {
				continue
			}
			if crl, err := x509.ParseRevocationList(block.Bytes); err == nil {
				list = append(list, crl)
			}
		}
	}
	return list, nil
}

// isSelfSigned returns true if the certificate is self-signed.
func isSelfSigned(certificate *x509.Certificate) bool {
	return bytes.Equal(certificate.RawIssuer, certificate.RawSubject)
}

// checkRevocation returns error if certificate was revoked, or revocation list was not found.
func checkRevocation(chain []*x509.Certificate, index int, crls []*x509.RevocationList, suppressCertificateRevocationUnknown bool) error {
	if index+1 >= len(chain) {
		return nil
	}
	foundValidCRL := false
	cert := chain[index]
	issuer := chain[index+1]
	isLeaf := index == 0
	if (issuer.KeyUsage & x509.KeyUsageCRLSign) == 0 {
		if !suppressCertificateRevocationUnknown {
			if isLeaf {
				return BadCertificateRevocationUnknown
			}
			return BadCertificateIssuerRevocationUnknown
		}
		return nil
	}
	now := time.Now()
	for _, crl := range crls {
		if crl == nil {
			continue
		}
		if !crl.ThisUpdate.IsZero() && now.Before(crl.ThisUpdate) {
			continue
		}
		if !crl.NextUpdate.IsZero() && !now.Before(crl.NextUpdate) {
			continue
		}
		if err := crl.CheckSignatureFrom(issuer); err != nil {
			continue
		}
		foundValidCRL = true
		for _, c := range crl.RevokedCertificateEntries {
			if c.SerialNumber != nil && c.SerialNumber.Cmp(cert.SerialNumber) == 0 {
				if isLeaf {
					return BadCertificateRevoked
				}
				return BadCertificateIssuerRevoked
			}
		}
		for _, c := range crl.RevokedCertificates {
			if c.SerialNumber != nil && c.SerialNumber.Cmp(cert.SerialNumber) == 0 {
				if isLeaf {
					return BadCertificateRevoked
				}
				return BadCertificateIssuerRevoked
			}
		}
	}
	if !foundValidCRL && !suppressCertificateRevocationUnknown {
		if isLeaf {
			return BadCertificateRevocationUnknown
		}
		return BadCertificateIssuerRevocationUnknown
	}
	return nil
}
