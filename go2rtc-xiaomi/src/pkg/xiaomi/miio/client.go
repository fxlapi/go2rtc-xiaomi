// Package miio implements the local Xiaomi miIO UDP protocol (port 54321),
// used to drive PTZ motors on cameras that do not expose the MISS command
// channel over their active stream (e.g. legacy TUTK Imilab/Chuangmi cams).
package miio

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"
)

// Client talks miIO UDP to one camera. Token must be the raw 16-byte device token.
type Client struct {
	ip    string
	token []byte
}

func New(ip string, token []byte) *Client {
	return &Client{ip: ip, token: token}
}

// Call sends a method with params and returns the device's "result" object.
func (c *Client) Call(method string, params any) (map[string]any, error) {
	if len(c.token) != 16 {
		return nil, errors.New("miio: invalid token length")
	}

	key := md5.Sum(c.token)
	iv := md5.Sum(append(key[:], c.token...))

	conn, err := net.Dial("udp", net.JoinHostPort(c.ip, "54321"))
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	// 1. hello handshake to obtain device id and base stamp.
	// These camera daemons only answer a hello whose trailing bytes are 0xff.
	hello := bytes.Repeat([]byte{0xff}, 32)
	hello[0], hello[1] = 0x21, 0x31
	binary.BigEndian.PutUint16(hello[2:4], 32)
	if err = conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return nil, err
	}
	if _, err = conn.Write(hello); err != nil {
		return nil, err
	}
	reply := make([]byte, 1024)
	n, err := conn.Read(reply)
	if err != nil {
		return nil, err
	}
	if n < 16 {
		return nil, errors.New("miio: short hello reply")
	}
	devID := reply[8:12]
	stamp := binary.BigEndian.Uint32(reply[12:16]) + 1

	payload, err := json.Marshal(map[string]any{
		"id":     time.Now().Nanosecond()%100000 + 1,
		"method": method,
		"params": params,
	})
	if err != nil {
		return nil, err
	}
	pad := 16 - len(payload)%16
	padded := make([]byte, len(payload)+pad)
	copy(padded, payload)
	for i := len(payload); i < len(padded); i++ {
		padded[i] = byte(pad)
	}

	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	enc := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(enc, padded)

	header := make([]byte, 32)
	header[0], header[1] = 0x21, 0x31
	binary.BigEndian.PutUint16(header[2:4], uint16(32+len(enc)))
	copy(header[8:12], devID)
	binary.BigEndian.PutUint32(header[12:16], stamp)
	sum := md5.Sum(append(append(header[:16], c.token...), enc...))
	copy(header[16:32], sum[:])

	if err = conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return nil, err
	}
	if _, err = conn.Write(append(header, enc...)); err != nil {
		return nil, err
	}
	resp := make([]byte, 4096)
	m, err := conn.Read(resp)
	if err != nil {
		return nil, err
	}
	if m < 32 {
		return nil, errors.New("miio: short reply")
	}

	// Honor the header length and trim to a full AES block multiple; UDP may
	// deliver a trailing/stray fragment that would otherwise break CBC.
	total := int(binary.BigEndian.Uint16(resp[2:4]))
	if total < 32 || total > m {
		total = m
	}
	ct := resp[32:total]
	if n := len(ct) / 16 * 16; n < 16 {
		return nil, errors.New("miio: short cipher reply")
	} else {
		ct = ct[:n]
	}

	dec := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, iv[:]).CryptBlocks(dec, ct)
	if padN := int(dec[len(dec)-1]); padN > 0 && padN <= 16 {
		dec = dec[:len(dec)-padN]
	}

	var v struct {
		Result map[string]any `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err = json.Unmarshal(dec, &v); err != nil {
		return nil, fmt.Errorf("miio: decode: %w (%s)", err, string(dec))
	}
	if v.Error != nil {
		return nil, fmt.Errorf("miio: %s", v.Error.Message)
	}
	return v.Result, nil
}
