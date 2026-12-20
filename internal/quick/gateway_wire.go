package quick

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
)

// Gateway (enterprise AIDP) WebSocket frames use AWS EventStream with a CBOR
// map {"payload": <JSON bytes>} instead of AIDP's base64 JSON envelope. The
// CBOR subset below covers every type Quick sends or the gateway sends: nil,
// bool, integers, floats, byte strings, text strings, arrays and maps.

func cborHead(major byte, n uint64) []byte {
	switch {
	case n < 24:
		return []byte{major<<5 | byte(n)}
	case n <= math.MaxUint8:
		return []byte{major<<5 | 24, byte(n)}
	case n <= math.MaxUint16:
		var b [3]byte
		b[0] = major<<5 | 25
		binary.BigEndian.PutUint16(b[1:], uint16(n))
		return b[:]
	case n <= math.MaxUint32:
		var b [5]byte
		b[0] = major<<5 | 26
		binary.BigEndian.PutUint32(b[1:], uint32(n))
		return b[:]
	default:
		var b [9]byte
		b[0] = major<<5 | 27
		binary.BigEndian.PutUint64(b[1:], n)
		return b[:]
	}
}

func cborWrite(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		buf.WriteByte(0xf6)
	case bool:
		if x {
			buf.WriteByte(0xf5)
		} else {
			buf.WriteByte(0xf4)
		}
	case int:
		return cborWriteInt(buf, int64(x))
	case int8:
		return cborWriteInt(buf, int64(x))
	case int16:
		return cborWriteInt(buf, int64(x))
	case int32:
		return cborWriteInt(buf, int64(x))
	case int64:
		return cborWriteInt(buf, x)
	case uint:
		buf.Write(cborHead(0, uint64(x)))
	case uint8:
		buf.Write(cborHead(0, uint64(x)))
	case uint16:
		buf.Write(cborHead(0, uint64(x)))
	case uint32:
		buf.Write(cborHead(0, uint64(x)))
	case uint64:
		buf.Write(cborHead(0, x))
	case float32:
		var b [5]byte
		b[0] = 0xfa
		binary.BigEndian.PutUint32(b[1:], math.Float32bits(x))
		buf.Write(b[:])
	case float64:
		var b [9]byte
		b[0] = 0xfb
		binary.BigEndian.PutUint64(b[1:], math.Float64bits(x))
		buf.Write(b[:])
	case []byte:
		buf.Write(cborHead(2, uint64(len(x))))
		buf.Write(x)
	case string:
		buf.Write(cborHead(3, uint64(len(x))))
		buf.WriteString(x)
	case []any:
		buf.Write(cborHead(4, uint64(len(x))))
		for _, item := range x {
			if err := cborWrite(buf, item); err != nil {
				return err
			}
		}
	case []string:
		buf.Write(cborHead(4, uint64(len(x))))
		for _, item := range x {
			buf.Write(cborHead(3, uint64(len(item))))
			buf.WriteString(item)
		}
	case map[string]any:
		buf.Write(cborHead(5, uint64(len(x))))
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			buf.Write(cborHead(3, uint64(len(k))))
			buf.WriteString(k)
			if err := cborWrite(buf, x[k]); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("cbor: unsupported type %T", v)
	}
	return nil
}

func cborWriteInt(buf *bytes.Buffer, v int64) error {
	if v >= 0 {
		buf.Write(cborHead(0, uint64(v)))
		return nil
	}
	if v == math.MinInt64 {
		buf.Write(cborHead(1, math.MaxUint64))
		return nil
	}
	buf.Write(cborHead(1, uint64(-v-1)))
	return nil
}

func cborEncode(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := cborWrite(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func cborReadArg(data []byte, ai byte) (uint64, int, error) {
	switch {
	case ai < 24:
		return uint64(ai), 0, nil
	case ai == 24:
		if len(data) < 1 {
			return 0, 0, errors.New("cbor: truncated uint8")
		}
		return uint64(data[0]), 1, nil
	case ai == 25:
		if len(data) < 2 {
			return 0, 0, errors.New("cbor: truncated uint16")
		}
		return uint64(binary.BigEndian.Uint16(data[:2])), 2, nil
	case ai == 26:
		if len(data) < 4 {
			return 0, 0, errors.New("cbor: truncated uint32")
		}
		return uint64(binary.BigEndian.Uint32(data[:4])), 4, nil
	case ai == 27:
		if len(data) < 8 {
			return 0, 0, errors.New("cbor: truncated uint64")
		}
		return binary.BigEndian.Uint64(data[:8]), 8, nil
	default:
		return 0, 0, fmt.Errorf("cbor: unsupported additional info %d", ai)
	}
}

func cborRead(data []byte) (any, []byte, error) {
	if len(data) == 0 {
		return nil, nil, errors.New("cbor: empty input")
	}
	b := data[0]
	major, ai := b>>5, b&0x1f
	if ai == 31 {
		// Indefinite-length containers/strings end at the 0xff break byte.
		// Quick's gateway CBOR encoder emits its frames this way.
		rest := data[1:]
		switch major {
		case 2:
			var out []byte
			for {
				if len(rest) == 0 {
					return nil, nil, errors.New("cbor: unterminated byte string")
				}
				if rest[0] == 0xff {
					return out, rest[1:], nil
				}
				v, next, err := cborRead(rest)
				if err != nil {
					return nil, nil, err
				}
				chunk, ok := v.([]byte)
				if !ok {
					return nil, nil, errors.New("cbor: byte string chunk is not bytes")
				}
				out = append(out, chunk...)
				rest = next
			}
		case 3:
			var sb strings.Builder
			for {
				if len(rest) == 0 {
					return nil, nil, errors.New("cbor: unterminated text string")
				}
				if rest[0] == 0xff {
					return sb.String(), rest[1:], nil
				}
				v, next, err := cborRead(rest)
				if err != nil {
					return nil, nil, err
				}
				chunk, ok := v.(string)
				if !ok {
					return nil, nil, errors.New("cbor: text string chunk is not text")
				}
				sb.WriteString(chunk)
				rest = next
			}
		case 4:
			out := []any{}
			for {
				if len(rest) == 0 {
					return nil, nil, errors.New("cbor: unterminated array")
				}
				if rest[0] == 0xff {
					return out, rest[1:], nil
				}
				v, next, err := cborRead(rest)
				if err != nil {
					return nil, nil, err
				}
				out = append(out, v)
				rest = next
			}
		case 5:
			out := map[string]any{}
			for {
				if len(rest) == 0 {
					return nil, nil, errors.New("cbor: unterminated map")
				}
				if rest[0] == 0xff {
					return out, rest[1:], nil
				}
				k, next, err := cborRead(rest)
				if err != nil {
					return nil, nil, err
				}
				if len(next) == 0 {
					return nil, nil, errors.New("cbor: truncated map value")
				}
				v, next2, err := cborRead(next)
				if err != nil {
					return nil, nil, err
				}
				key := ""
				switch kv := k.(type) {
				case string:
					key = kv
				case []byte:
					key = string(kv)
				default:
					key = fmt.Sprint(kv)
				}
				out[key] = v
				rest = next2
			}
		default:
			return nil, nil, fmt.Errorf("cbor: indefinite length unsupported for major type %d", major)
		}
	}
	arg, used, err := cborReadArg(data[1:], ai)
	if err != nil {
		return nil, nil, err
	}
	rest := data[1+used:]
	switch major {
	case 0:
		return arg, rest, nil
	case 1:
		if arg > math.MaxInt64 {
			return -math.MaxInt64 - 1, rest, nil
		}
		return -int64(arg) - 1, rest, nil
	case 2:
		if arg > uint64(len(rest)) {
			return nil, nil, errors.New("cbor: truncated byte string")
		}
		cp := make([]byte, arg)
		copy(cp, rest[:arg])
		return cp, rest[arg:], nil
	case 3:
		if arg > uint64(len(rest)) {
			return nil, nil, errors.New("cbor: truncated text string")
		}
		return string(rest[:arg]), rest[arg:], nil
	case 4:
		if arg > uint64(len(rest))+1 {
			return nil, nil, errors.New("cbor: array too long")
		}
		out := make([]any, 0, arg)
		for range arg {
			var v any
			v, rest, err = cborRead(rest)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, v)
		}
		return out, rest, nil
	case 5:
		if arg > uint64(len(rest))+1 {
			return nil, nil, errors.New("cbor: map too long")
		}
		out := make(map[string]any, arg)
		for range arg {
			var k, v any
			k, rest, err = cborRead(rest)
			if err != nil {
				return nil, nil, err
			}
			v, rest, err = cborRead(rest)
			if err != nil {
				return nil, nil, err
			}
			key := ""
			switch kv := k.(type) {
			case string:
				key = kv
			case []byte:
				key = string(kv)
			default:
				key = fmt.Sprint(kv)
			}
			out[key] = v
		}
		return out, rest, nil
	case 6:
		// Tagged item: read and keep its content.
		v, rest2, err := cborRead(rest)
		if err != nil {
			return nil, nil, err
		}
		return v, rest2, nil
	case 7:
		switch ai {
		case 20:
			return false, rest, nil
		case 21:
			return true, rest, nil
		case 22, 23:
			return nil, rest, nil
		case 24:
			return arg, rest, nil
		case 25:
			// half-precision float
			if len(data) < 3 {
				return nil, nil, errors.New("cbor: truncated float16")
			}
			return float16(uint16(arg)), rest, nil
		case 26:
			return float64(math.Float32frombits(uint32(arg))), rest, nil
		case 27:
			return math.Float64frombits(arg), rest, nil
		default:
			return nil, rest, nil
		}
	default:
		return nil, nil, fmt.Errorf("cbor: unknown major type %d", major)
	}
}

// float16 converts an IEEE 754 half-precision value to float64.
func float16(h uint16) float64 {
	sign := h >> 15
	exp := int((h >> 10) & 0x1f)
	mant := int(h & 0x3ff)
	var v float64
	switch exp {
	case 0:
		v = math.Ldexp(float64(mant), -24)
	case 31:
		if mant == 0 {
			v = math.Inf(1)
		} else {
			v = math.NaN()
		}
	default:
		v = math.Ldexp(float64(mant+1024), exp-25)
	}
	if sign == 1 {
		return -v
	}
	return v
}

func cborDecode(data []byte) (any, error) {
	v, rest, err := cborRead(data)
	if err != nil {
		return nil, err
	}
	if len(rest) != 0 {
		return nil, errors.New("cbor: trailing bytes")
	}
	return v, nil
}

// EncodeGatewayFrame wraps an inner Quick JSON frame into a gateway
// rawInputEvent EventStream message carrying CBOR {"payload": <json>}.
func EncodeGatewayFrame(inner any) ([]byte, error) {
	innerBytes, err := MarshalAIDPInner(inner)
	if err != nil {
		return nil, err
	}
	payload, err := cborEncode(map[string]any{"payload": innerBytes})
	if err != nil {
		return nil, err
	}
	return EncodeEventStreamMessage(map[string]string{
		":event-type":   "rawInputEvent",
		":content-type": "application/cbor",
		":message-type": "event",
	}, payload), nil
}

// DecodeGatewayEvent unwraps a gateway EventStream message: CBOR map
// {"payload": <json bytes or string>} to its inner JSON frame. nil means a
// keepalive or ignored frame.
func DecodeGatewayEvent(msg RawEventStreamMessage) *DecodedAIDPFrame {
	mt := headerString(msg.Headers, ":message-type")
	if mt == "error" || mt == "exception" {
		code := headerString(msg.Headers, ":error-code")
		if code == "" {
			code = headerString(msg.Headers, ":exception-type")
		}
		if code == "" {
			code = mt
		}
		emsg := headerString(msg.Headers, ":error-message")
		if emsg == "" && len(msg.Payload) > 0 {
			if value, err := cborDecode(msg.Payload); err == nil {
				if m, ok := value.(map[string]any); ok {
					if s, ok := m["message"].(string); ok {
						emsg = s
					} else if s, ok := m["Message"].(string); ok {
						emsg = s
					}
				}
			}
			if emsg == "" {
				emsg = string(msg.Payload)
			}
		}
		return &DecodedAIDPFrame{IsError: true, ErrorCode: code, ErrorMsg: emsg}
	}
	if len(msg.Payload) == 0 {
		return nil
	}
	value, err := cborDecode(msg.Payload)
	if err != nil {
		return nil
	}
	m, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	var raw []byte
	switch inner := m["payload"].(type) {
	case []byte:
		raw = inner
	case string:
		raw = []byte(inner)
	default:
		return nil
	}
	if len(raw) == 0 {
		return nil
	}
	return &DecodedAIDPFrame{RawJSON: raw}
}
