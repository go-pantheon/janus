package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/go-pantheon/fabrica-util/security/aes"
	"github.com/go-pantheon/fabrica-util/security/certificate"
	"github.com/go-pantheon/janus/app/gate/internal/conf"
	"github.com/go-pantheon/janus/app/gate/internal/intra/net/service"
	"github.com/go-pantheon/janus/app/gate/internal/pkg/security"
	gate "github.com/go-pantheon/janus/gen/api/server/gate/intra/v1"
	"google.golang.org/protobuf/proto"
)

const (
	demoColor    = "blue"
	demoSID      = int64(1)
	demoZone     = uint32(1)
	demoLocation = int32(demoZone)
)

type credentials struct {
	tickets   [2]string
	clientKey ed25519.PrivateKey
	serverKey ed25519.PublicKey
	cipher    *aes.Cipher
}

func (c *credentials) issuePositiveTicket(uid, sid int64, color string) (string, error) {
	if c == nil || c.cipher == nil {
		return "", errors.New("凭据加密器未初始化")
	}
	if uid <= 0 {
		return "", fmt.Errorf("票据 UID 必须为正整数: %d", uid)
	}
	if sid <= 0 {
		return "", fmt.Errorf("票据 SID 必须为正整数: %d", sid)
	}
	if !service.ValidBroadcastColor(color) {
		return "", fmt.Errorf("票据颜色无效: %q", color)
	}
	return c.issueTicket(uid, sid, color)
}

func (c *credentials) issueTicket(uid, sid int64, color string) (string, error) {
	if c == nil || c.cipher == nil {
		return "", errors.New("凭据加密器未初始化")
	}
	raw, err := proto.Marshal(&gate.AuthToken{
		AccountId: uid,
		ServerId:  sid,
		Location:  demoLocation,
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
		ticket, err := c.issuePositiveTicket(uid, demoSID, demoColor)
		if err != nil {
			return nil, err
		}
		c.tickets[i] = ticket
	}
	return c, nil
}
