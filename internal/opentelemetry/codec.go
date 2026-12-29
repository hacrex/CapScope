package opentelemetry

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	jsonType   = "application/json"
	binaryType = "application/x-protobuf"
	maxBody    = 2 << 20
	maxDepth   = 64
)

var (
	errTooLarge    = errors.New("OTLP payload exceeds 2 MiB")
	errUnsupported = errors.New("unsupported OTLP content type or encoding")
	errInvalid     = errors.New("invalid OTLP payload")
)

func readBounded(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxBody+1))
	if len(b) > maxBody {
		return nil, errTooLarge
	}
	return b, err
}

func decode(req *http.Request, msg proto.Message) (string, error) {
	typ, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil || (typ != jsonType && typ != binaryType) {
		return jsonType, errUnsupported
	}
	encoding := strings.ToLower(strings.TrimSpace(strings.Join(req.Header.Values("Content-Encoding"), ",")))
	if encoding != "" && encoding != "identity" && encoding != "gzip" {
		return typ, errUnsupported
	}
	if req.ContentLength > maxBody {
		return typ, errTooLarge
	}
	body, err := readBounded(req.Body)
	if err != nil {
		return typ, err
	}
	if encoding == "gzip" {
		z, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return typ, errInvalid
		}
		defer func() { _ = z.Close() }()
		body, err = readBounded(z)
		if err != nil {
			return typ, err
		}
	}
	if typ == binaryType {
		opts := proto.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: maxDepth}
		return typ, opts.Unmarshal(body, msg)
	}
	return typ, decodeJSON(body, msg)
}

// OTLP uses hex for trace and span IDs, whereas ProtoJSON expects base64 for
// every bytes field. Only translate known ID fields. Preserve numbers, other
// bytes values, duplicate fields and unknown extensions for the proto decoder.
func decodeJSON(body []byte, msg proto.Message) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var out bytes.Buffer
	var pos int64
	var walk func(protoreflect.MessageDescriptor, int) error
	walk = func(desc protoreflect.MessageDescriptor, depth int) error {
		if depth > maxDepth {
			return errInvalid
		}
		tok, err := dec.Token()
		if err != nil {
			return errInvalid
		}
		switch tok {
		case json.Delim('['):
			if depth == 0 {
				return errInvalid
			}
			for dec.More() {
				if err := walk(desc, depth+1); err != nil {
					return err
				}
			}
		case json.Delim('{'):
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return errInvalid
				}
				name, ok := key.(string)
				if !ok {
					return errInvalid
				}
				field := desc.Fields().ByJSONName(name)
				if field == nil {
					// Reject snake_case aliases and requests for another signal.
					if desc.Fields().ByName(protoreflect.Name(name)) != nil ||
						(depth == 0 && (name == "resourceLogs" || name == "resourceMetrics" || name == "resourceSpans")) {
						return errInvalid
					}
					var skip json.RawMessage
					if dec.Decode(&skip) != nil {
						return errInvalid
					}
					continue
				}
				if field.Message() != nil {
					if err := walk(field.Message(), depth+1); err != nil {
						return err
					}
					continue
				}
				start := dec.InputOffset()
				var raw json.RawMessage
				if dec.Decode(&raw) != nil {
					return errInvalid
				}
				if field.Kind() == protoreflect.EnumKind && raw[0] == '"' {
					return errInvalid
				}
				if field.Kind() != protoreflect.BytesKind || (name != "traceId" && name != "spanId" && name != "parentSpanId") {
					continue
				}
				var id string
				if json.Unmarshal(raw, &id) != nil {
					return errInvalid
				}
				b, err := hex.DecodeString(id)
				if err != nil || (len(b) != 0 && ((name == "traceId" && len(b) != 16) || (name != "traceId" && len(b) != 8))) {
					return errInvalid
				}
				out.Write(body[pos:start])
				out.WriteString(`:"`)
				out.WriteString(base64.StdEncoding.EncodeToString(b))
				out.WriteByte('"')
				pos = dec.InputOffset()
			}
		default:
			return errInvalid
		}
		_, err = dec.Token()
		return err
	}
	if err := walk(msg.ProtoReflect().Descriptor(), 0); err != nil {
		return err
	}
	if pos > 0 {
		out.Write(body[pos:])
		body = out.Bytes()
	}
	opts := protojson.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: maxDepth}
	return opts.Unmarshal(body, msg)
}

func respond(w http.ResponseWriter, typ string, code int, msg proto.Message) {
	var data []byte
	var err error
	if typ == binaryType {
		data, err = proto.Marshal(msg)
	} else {
		data, err = protojson.Marshal(msg)
	}
	if err != nil {
		http.Error(w, "cannot encode OTLP response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", typ)
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

func reject(w http.ResponseWriter, typ string, code int, reason codes.Code, message string) {
	respond(w, typ, code, &status.Status{Code: int32(reason), Message: message})
}
