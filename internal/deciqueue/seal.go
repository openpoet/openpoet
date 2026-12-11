package deciqueue

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
)

// Directions of a mailbox: the app reads to-app, the client reads to-client.
const (
	ToApp    = "to-app"
	ToClient = "to-client"
)

// Seal encrypts a message for a mailbox direction (contract §2):
// base64url(nonce ‖ ciphertext ‖ tag), AES-256-GCM, with "<mailbox>/<direction>"
// as additional data.
func Seal(key []byte, mailbox, direction string, plain []byte) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return b64.EncodeToString(gcm.Seal(nonce, nonce, plain, []byte(mailbox+"/"+direction))), nil
}

// Open decrypts what Seal produced; it fails for another key, mailbox or direction.
func Open(key []byte, mailbox, direction, sealed string) ([]byte, error) {
	raw, err := b64.DecodeString(sealed)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("sealed message too short")
	}
	return gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], []byte(mailbox+"/"+direction))
}
