package restream

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"github.com/shaunschembri/restreamer/pkg/restream/request"
)

type decrypter interface {
	decrypt(payload []byte, final bool) ([]byte, error)
	init(ctx context.Context) error
	info() string
}

type aes128 struct {
	iv         string
	keyURL     string
	bufferSize int
	request    request.Request
	mode       cipher.BlockMode
}

func (a aes128) info() string {
	return "AES128"
}

func (a *aes128) init(ctx context.Context) error {
	keyFileResponse, err := a.request.Do(ctx, a.keyURL)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer keyFileResponse.Body.Close()

	key, err := io.ReadAll(keyFileResponse.Body)
	if err != nil {
		return fmt.Errorf("cannot read key from %s: %w", a.keyURL, err)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return fmt.Errorf("cannot create new AES cipher: %w", err)
	}

	iv, err := decodeIV(a.iv)
	if err != nil {
		return fmt.Errorf("cannot decode IV %s: %w", a.iv, err)
	}

	a.mode = cipher.NewCBCDecrypter(block, iv)

	return nil
}

// decodeIV decodes a 128-bit IV expressed as a hexadecimal string. The value
// may carry a 0x prefix and may omit leading zeroes, in which case it is
// left-padded with zeroes to the full 16 byte length.
func decodeIV(iv string) ([]byte, error) {
	iv = strings.TrimPrefix(strings.TrimPrefix(iv, "0x"), "0X")
	if iv == "" {
		return make([]byte, aes.BlockSize), nil
	}

	if len(iv) > aes.BlockSize*2 {
		return nil, fmt.Errorf("IV %q is longer than %d hex characters", iv, aes.BlockSize*2)
	}

	if len(iv)%2 != 0 {
		return nil, fmt.Errorf("IV %q has an odd number of hex characters", iv)
	}

	decoded, err := hex.DecodeString(iv)
	if err != nil {
		return nil, err
	}

	if len(decoded) < aes.BlockSize {
		padded := make([]byte, aes.BlockSize)
		copy(padded[aes.BlockSize-len(decoded):], decoded)
		decoded = padded
	}

	return decoded, nil
}

// decrypt decrypts a chunk of a segment. PKCS#7 padding is only removed from
// the final chunk of the segment; removing it from intermediate chunks would
// truncate valid media data at every chunk boundary.
func (a *aes128) decrypt(payload []byte, final bool) ([]byte, error) {
	payloadSize := len(payload)
	if payloadSize == 0 {
		return payload, nil
	}
	if payloadSize%aes.BlockSize != 0 {
		return nil, fmt.Errorf("payload size is not a multiple of %d", aes.BlockSize)
	}

	// Decrypt payload in place.
	a.mode.CryptBlocks(payload, payload)

	if !final {
		return payload, nil
	}

	return removePKCS7Padding(payload), nil
}

func removePKCS7Padding(payload []byte) []byte {
	payloadSize := len(payload)

	// If the last byte is bigger than the block size (16) or is not a
	// multiple of 4, then there is no padding and the entire decrypted
	// payload is returned.
	lastByte := int(payload[payloadSize-1])
	if lastByte == 0 || lastByte > aes.BlockSize || lastByte%4 != 0 {
		return payload
	}

	// As per PKCS#7 specification the last byte value contains the number of
	// bytes that were added as padding and all these extra bytes have the same
	// value as the last byte.
	for _, paddingByte := range payload[payloadSize-lastByte:] {
		if paddingByte != byte(lastByte) {
			return payload
		}
	}

	return payload[:payloadSize-lastByte]
}
