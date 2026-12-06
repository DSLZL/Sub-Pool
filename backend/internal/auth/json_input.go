package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
)

type JSONOptions struct {
	Required []string
	Optional []string
	Limit    int64
}

type JSONInput struct {
	body   []byte
	fields map[string]json.RawMessage
}

func (in JSONInput) Field(name string) json.RawMessage {
	return in.fields[name]
}

func Decode[T any](in JSONInput) (T, error) {
	var value T
	d := json.NewDecoder(bytes.NewReader(in.body))
	d.DisallowUnknownFields()
	if err := d.Decode(&value); err != nil {
		return value, ErrInput
	}
	return value, nil
}

type JSONHandler func(context.Context, string, JSONInput) (any, error)

func DecodeJSON[T, R any](run func(context.Context, string, T) (R, error)) JSONHandler {
	return func(ctx context.Context, token string, input JSONInput) (any, error) {
		value, err := Decode[T](input)
		if err != nil {
			return nil, err
		}
		return run(ctx, token, value)
	}
}

func readJSON(w http.ResponseWriter, r *http.Request, options JSONOptions) (JSONInput, error) {
	if len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Encoding") != "" {
		return JSONInput{}, ErrInput
	}
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(params) > 1 || len(params) == 1 && !strings.EqualFold(params["charset"], "utf-8") {
		return JSONInput{}, ErrInput
	}
	limit := options.Limit
	if limit == 0 {
		limit = 65536
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil || !validJSONUnicode(body) {
		return JSONInput{}, ErrInput
	}
	fields, err := ObjectFields(body, options.Required, options.Optional, false)
	return JSONInput{body: body, fields: fields}, err
}

// ObjectFields validates one object with exact field names and no duplicate keys.
func ObjectFields(body []byte, required, optional []string, allowNull bool) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(body))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return nil, ErrInput
	}
	fields := make(map[string]json.RawMessage, len(required)+len(optional))
	for d.More() {
		token, err = d.Token()
		name, ok := token.(string)
		if err != nil || !ok || fields[name] != nil || !slices.Contains(required, name) && !slices.Contains(optional, name) {
			return nil, ErrInput
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil || !allowNull && bytes.Equal(value, []byte("null")) {
			return nil, ErrInput
		}
		fields[name] = value
	}
	token, err = d.Token()
	if err != nil || token != json.Delim('}') {
		return nil, ErrInput
	}
	for _, name := range required {
		if fields[name] == nil {
			return nil, ErrInput
		}
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, ErrInput
	}
	return fields, nil
}
