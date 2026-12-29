package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509/pkix"
	"encoding/base64"
	"time"

	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/fabrica-util/security/certificate"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/security"
	gate "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	"google.golang.org/protobuf/proto"
)

const demoColor = "blue"

type credentials struct {
	tickets   [2]string
	clientKey ed25519.PrivateKey
	serverKey ed25519.PublicKey
	cipher    *aes.Cipher
}

func (c *credentials) issueTicket(uid, sid int64, color string) (string, error) {
	raw, err := proto.Marshal(&gate.AuthToken{
		AccountId: uid,
		ServerId:  sid,
		Status:    1,
		Color:     color,
		Rand:      rand.Text(),
		Timeout:   time.Now().Add(time.Minute).Unix(),
	})
	if err != nil {
		return "", err
	}
	sealed, err := c.cipher.Encrypt(raw)
	if err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(sealed), nil
}

// security.Init installs process-wide keys once. Each run is a new process.
func issueCredentials() (*credentials, error) {
	client, err := certificate.CreateSelfSignedCert(pkix.Name{CommonName: "roomdemo-client"}, 1)
	if err != nil {
		return nil, err
	}
	server, err := certificate.CreateSelfSignedCert(pkix.Name{CommonName: "roomdemo-server"}, 1)
	if err != nil {
		return nil, err
	}
	pem, err := certificate.ExportPriToPEM(server.KeyPair.Pri)
	if err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	rand.Read(key)
	cipher, err := aes.NewAESCipher(key)
	if err != nil {
		return nil, err
	}
	if err := security.Init(&conf.Secret{AccountAesKey: string(key), ServerCertPrivateKey: string(pem), ClientCert: string(client.CertPEM)}); err != nil {
		return nil, err
	}
	c := &credentials{clientKey: client.KeyPair.Pri, serverKey: server.KeyPair.Pub, cipher: cipher}
	for i, uid := range [...]int64{17, 82} {
		ticket, err := c.issueTicket(uid, 1, demoColor)
		if err != nil {
			return nil, err
		}
		c.tickets[i] = ticket
	}
	return c, nil
}
