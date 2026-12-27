package mitm

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// OAuthTokenPayloadParams configures the Antigravity unified state sync protobuf payload.
type OAuthTokenPayloadParams struct {
	RefreshToken     string
	AccessToken      string
	ProjectID        string
	IsGCPTOS         bool
	IDToken          string
	Email            string
	ServiceMachineID string
}

func encodeVarint(val uint64) []byte {
	var buf [10]byte
	i := 0
	for val >= 0x80 {
		buf[i] = byte(val&0x7f) | 0x80
		val >>= 7
		i++
	}
	buf[i] = byte(val)
	return buf[:i+1]
}

func encodeTag(fieldNumber uint64, wireType uint64) []byte {
	return encodeVarint((fieldNumber << 3) | wireType)
}

func encodeLengthDelimited(fieldNumber uint64, data []byte) []byte {
	tag := encodeTag(fieldNumber, 2)
	length := encodeVarint(uint64(len(data)))
	out := make([]byte, 0, len(tag)+len(length)+len(data))
	out = append(out, tag...)
	out = append(out, length...)
	out = append(out, data...)
	return out
}

func isPersonalEmailDomain(email string) bool {
	lower := strings.ToLower(strings.TrimSpace(email))
	for _, suffix := range []string{"@gmail.com", "@outlook.com", "@hotmail.com", "@qq.com", "@163.com"} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// BuildOAuthTokenPayload encodes authStateWithContextSentinelKey and oauthTokenInfoSentinelKey
// into a Base64-encoded protobuf payload for antigravityUnifiedStateSync.oauthToken.
func BuildOAuthTokenPayload(p OAuthTokenPayloadParams) (string, error) {
	if strings.TrimSpace(p.RefreshToken) == "" {
		return "", errors.New("mitm: refresh token is required for protobuf payload")
	}
	effectiveGCPTOS := p.IsGCPTOS && !isPersonalEmailDomain(p.Email)
	expirySecs := uint64(time.Now().Unix() + 3600)

	var expirySub []byte
	expirySub = append(expirySub, encodeTag(1, 0)...)
	expirySub = append(expirySub, encodeVarint(expirySecs)...)
	expirySub = append(expirySub, encodeTag(2, 0)...)
	expirySub = append(expirySub, encodeVarint(0)...)

	var inner []byte
	inner = append(inner, encodeLengthDelimited(1, []byte(p.AccessToken))...)
	inner = append(inner, encodeLengthDelimited(2, []byte("Bearer"))...)
	inner = append(inner, encodeLengthDelimited(3, []byte(p.RefreshToken))...)
	inner = append(inner, encodeLengthDelimited(4, expirySub)...)
	if p.IDToken != "" {
		inner = append(inner, encodeLengthDelimited(5, []byte(p.IDToken))...)
	}
	if effectiveGCPTOS {
		inner = append(inner, encodeTag(6, 0)...)
		inner = append(inner, encodeVarint(1)...)
	}
	innerB64 := base64.StdEncoding.EncodeToString(inner)

	authCtx := map[string]any{
		"state": "signedIn",
		"context": map[string]any{
			"project":           p.ProjectID,
			"showProjectError":  false,
			"errorMessage":      "",
			"ineligibleMessage": "",
			"verificationUrl":   "",
			"isGcpTos":          effectiveGCPTOS,
			"browserOpenFailed": false,
			"appealUrl":         "",
			"appealLinkText":    "",
		},
	}
	authCtxJSON, err := json.Marshal(authCtx)
	if err != nil {
		return "", fmt.Errorf("mitm: marshal auth context: %w", err)
	}

	entry0 := append(
		encodeLengthDelimited(1, []byte("authStateWithContextSentinelKey")),
		encodeLengthDelimited(2, encodeLengthDelimited(1, authCtxJSON))...,
	)
	entry1 := append(
		encodeLengthDelimited(1, []byte("oauthTokenInfoSentinelKey")),
		encodeLengthDelimited(2, encodeLengthDelimited(1, []byte(innerB64)))...,
	)

	outer := append(encodeLengthDelimited(1, entry0), encodeLengthDelimited(1, entry1)...)
	return base64.StdEncoding.EncodeToString(outer), nil
}

// BuildUserStatusPayload encodes the minimal Base64 protobuf payload for userStatus.
func BuildUserStatusPayload(email string) string {
	email = strings.TrimSpace(email)
	if email == "" {
		return ""
	}
	inner := append(encodeLengthDelimited(3, []byte(email)), encodeLengthDelimited(7, []byte(email))...)
	innerB64 := base64.StdEncoding.EncodeToString(inner)
	entry := append(
		encodeLengthDelimited(1, []byte("userStatusSentinelKey")),
		encodeLengthDelimited(2, encodeLengthDelimited(1, []byte(innerB64)))...,
	)
	return base64.StdEncoding.EncodeToString(encodeLengthDelimited(1, entry))
}

// BuildEnterprisePreferencesPayload encodes the Base64 protobuf payload for enterprisePreferences.
func BuildEnterprisePreferencesPayload(projectID string) string {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return ""
	}
	entry := append(
		encodeLengthDelimited(1, []byte("enterpriseGcpProjectId")),
		encodeLengthDelimited(2, encodeLengthDelimited(1, []byte(projectID)))...,
	)
	return base64.StdEncoding.EncodeToString(encodeLengthDelimited(1, entry))
}

// DecodeOAuthTokenPayload extracts the refresh token and access token from an encoded
// antigravityUnifiedStateSync.oauthToken Base64 protobuf payload.
func DecodeOAuthTokenPayload(b64 string) (refreshToken, accessToken string, err error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return "", "", err
	}
	entries, err := parseProtoFields(raw)
	if err != nil {
		return "", "", err
	}
	for _, f := range entries {
		if f.num != 1 || f.wire != 2 {
			continue
		}
		kv, err := parseProtoFields(f.bytes)
		if err != nil {
			continue
		}
		key, valSub := findKV(kv)
		if key != "oauthTokenInfoSentinelKey" {
			continue
		}
		valFields, err := parseProtoFields(valSub)
		if err != nil || len(valFields) == 0 {
			continue
		}
		innerRaw, err := base64.StdEncoding.DecodeString(string(valFields[0].bytes))
		if err != nil {
			continue
		}
		tokFields, err := parseProtoFields(innerRaw)
		if err != nil {
			continue
		}
		for _, tf := range tokFields {
			if tf.wire == 2 && tf.num == 1 {
				accessToken = string(tf.bytes)
			}
			if tf.wire == 2 && tf.num == 3 {
				refreshToken = string(tf.bytes)
			}
		}
	}
	if refreshToken == "" && accessToken == "" {
		return "", "", errors.New("mitm: oauthTokenInfoSentinelKey not found in payload")
	}
	return refreshToken, accessToken, nil
}

type protoField struct {
	num   uint64
	wire  uint64
	bytes []byte
}

func parseProtoFields(data []byte) ([]protoField, error) {
	var fields []protoField
	i := 0
	for i < len(data) {
		tag, n := decodeVarint(data[i:])
		if n <= 0 {
			return nil, errors.New("mitm: invalid protobuf varint")
		}
		i += n
		num, wire := tag>>3, tag&0x7
		switch wire {
		case 0:
			_, vn := decodeVarint(data[i:])
			if vn <= 0 {
				return nil, errors.New("mitm: invalid protobuf varint value")
			}
			i += vn
			fields = append(fields, protoField{num: num, wire: wire})
		case 2:
			ln, lnBytes := decodeVarint(data[i:])
			if lnBytes <= 0 || i+lnBytes+int(ln) > len(data) {
				return nil, errors.New("mitm: invalid protobuf length-delimited field")
			}
			i += lnBytes
			fields = append(fields, protoField{num: num, wire: wire, bytes: data[i : i+int(ln)]})
			i += int(ln)
		default:
			return nil, fmt.Errorf("mitm: unsupported protobuf wire type %d", wire)
		}
	}
	return fields, nil
}

func decodeVarint(data []byte) (uint64, int) {
	var val uint64
	for i := 0; i < len(data) && i < 10; i++ {
		b := data[i]
		val |= uint64(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return val, i + 1
		}
	}
	return 0, 0
}

func findKV(fields []protoField) (string, []byte) {
	var key string
	var val []byte
	for _, f := range fields {
		if f.wire == 2 && f.num == 1 {
			key = string(f.bytes)
		}
		if f.wire == 2 && f.num == 2 {
			val = f.bytes
		}
	}
	return key, val
}
