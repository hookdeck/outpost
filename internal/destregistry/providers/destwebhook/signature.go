package destwebhook

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"sort"
	"text/template"
	"text/template/parse"
	"time"

	"github.com/Masterminds/sprig/v3"
)

// templateFuncNames are the sprig functions available in webhook templates, in
// addition to Go's built-in template functions. Keep in sync with the list in
// docs/content/destinations/webhook.mdoc.
var templateFuncNames = []string{
	"join",
	"upper",
	"lower",
	"trim",
	"trimPrefix",
	"trimSuffix",
	"replace",
	"b64enc",
	"default",
}

var templateFuncs = func() template.FuncMap {
	all := sprig.TxtFuncMap()
	funcs := make(template.FuncMap, len(templateFuncNames))
	for _, name := range templateFuncNames {
		funcs[name] = all[name]
	}
	return funcs
}()

type SignaturePayload struct {
	EventID   string
	Topic     string
	Timestamp time.Time
	Body      string
}

type HeaderPayload struct {
	EventID    string
	Topic      string
	Timestamp  time.Time
	Signatures []string
}

type SigningAlgorithm interface {
	Sign(key string, content string, encoder SignatureEncoder) string
	Verify(key string, content string, signature string, encoder SignatureEncoder) bool
	Name() string
}

type SignatureFormatter interface {
	Format(content SignaturePayload) (string, error)
}

type HeaderFormatter interface {
	Format(content HeaderPayload) (string, error)
}

type SignatureEncoder interface {
	Encode([]byte) string
}

type HexEncoder struct{}

func (e HexEncoder) Encode(b []byte) string {
	return hex.EncodeToString(b)
}

type Base64Encoder struct{}

func (e Base64Encoder) Encode(b []byte) string {
	return base64.StdEncoding.EncodeToString(b)
}

type SignatureFormatterImpl struct {
	template *template.Template
	// pieces is the template split into parts that can be written straight
	// into a hash, or nil when the template uses the body in any other way.
	pieces []signaturePiece
}

// signaturePiece is one top-level part of a content template: literal text,
// a bare {{.Body}}, or an action that reads only EventID, Topic and Timestamp.
type signaturePiece struct {
	text   []byte
	body   bool
	action *template.Template
}

func NewSignatureFormatter(templateStr string) (*SignatureFormatterImpl, error) {
	if templateStr == "" {
		return nil, fmt.Errorf("signature content template is required")
	}

	tmpl := template.New("signature").Funcs(templateFuncs)

	parsed, err := tmpl.Parse(templateStr)
	if err != nil {
		return nil, fmt.Errorf("invalid signature content template %q: %w", templateStr, err)
	}

	return &SignatureFormatterImpl{template: parsed, pieces: signaturePieces(parsed)}, nil
}

// signaturePieces splits a parsed content template into pieces whose outputs,
// concatenated, equal the rendered template. It returns nil when the template
// reads the body other than as a bare top-level {{.Body}} (functions on it,
// conditions, variables, the whole payload) or uses any other construct; those
// templates are rendered in full.
func signaturePieces(tmpl *template.Template) []signaturePiece {
	if tmpl.Tree == nil || tmpl.Tree.Root == nil {
		return nil
	}
	pieces := []signaturePiece{}
	for _, node := range tmpl.Tree.Root.Nodes {
		switch n := node.(type) {
		case *parse.TextNode:
			pieces = append(pieces, signaturePiece{text: n.Text})
		case *parse.CommentNode:
		case *parse.ActionNode:
			if isBareBody(n.Pipe) {
				pieces = append(pieces, signaturePiece{body: true})
				continue
			}
			if !pipeSkipsBody(n.Pipe) {
				return nil
			}
			action, err := template.New(tmpl.Name()).Funcs(templateFuncs).Parse(n.String())
			if err != nil {
				return nil
			}
			pieces = append(pieces, signaturePiece{action: action})
		default:
			return nil
		}
	}
	return pieces
}

// isBareBody reports whether pipe is exactly .Body.
func isBareBody(pipe *parse.PipeNode) bool {
	if pipe == nil || len(pipe.Decl) > 0 || len(pipe.Cmds) != 1 || len(pipe.Cmds[0].Args) != 1 {
		return false
	}
	field, ok := pipe.Cmds[0].Args[0].(*parse.FieldNode)
	return ok && len(field.Ident) == 1 && field.Ident[0] == "Body"
}

// pipeSkipsBody reports whether pipe reads nothing but EventID, Topic and
// Timestamp, through functions, literals and nested pipelines. Anything else,
// including variables and the dot, counts as reading the body.
func pipeSkipsBody(pipe *parse.PipeNode) bool {
	if pipe == nil || len(pipe.Decl) > 0 {
		return false
	}
	for _, cmd := range pipe.Cmds {
		for _, arg := range cmd.Args {
			if !argSkipsBody(arg) {
				return false
			}
		}
	}
	return true
}

func argSkipsBody(node parse.Node) bool {
	switch n := node.(type) {
	case *parse.FieldNode:
		switch n.Ident[0] {
		case "EventID", "Topic", "Timestamp":
			return true
		}
		return false
	case *parse.IdentifierNode, *parse.StringNode, *parse.NumberNode, *parse.BoolNode, *parse.NilNode:
		return true
	case *parse.PipeNode:
		return pipeSkipsBody(n)
	case *parse.ChainNode:
		return argSkipsBody(n.Node)
	default:
		return false
	}
}

// sign writes the pieces into one HMAC per key and returns the signatures in
// key order. Hashing the pieces one after another gives the same digest as
// hashing the rendered template, without building it.
func (f *SignatureFormatterImpl) sign(content SignaturePayload, body []byte, algo *HmacAlgo, keys []string, encoder SignatureEncoder) ([]string, error) {
	macs := make([]hash.Hash, len(keys))
	writers := make([]io.Writer, len(keys))
	for i, key := range keys {
		macs[i] = hmac.New(algo.hash, []byte(key))
		writers[i] = macs[i]
	}
	w := io.MultiWriter(writers...)
	for _, p := range f.pieces {
		switch {
		case p.body:
			w.Write(body)
		case p.action != nil:
			if err := p.action.Execute(w, content); err != nil {
				// Render the whole template for the error, so it reads the
				// same as on the rendering path.
				if _, ferr := f.Format(content); ferr != nil {
					return nil, ferr
				}
				return nil, fmt.Errorf("signature content template execution failed: %w", err)
			}
		default:
			w.Write(p.text)
		}
	}
	var signatures []string
	for _, mac := range macs {
		signatures = append(signatures, encoder.Encode(mac.Sum(nil)))
	}
	return signatures, nil
}

// Format renders the content template. Parsing only validates syntax; field
// references are resolved against the payload at execution, so a template that
// constructs fine can still fail here. The error is returned so the caller can
// fail the delivery instead of taking the process down.
func (f *SignatureFormatterImpl) Format(content SignaturePayload) (string, error) {
	var buf bytes.Buffer
	if err := f.template.Execute(&buf, content); err != nil {
		return "", fmt.Errorf("signature content template execution failed: %w", err)
	}
	return buf.String(), nil
}

type HeaderFormatterImpl struct {
	template *template.Template
}

func NewHeaderFormatter(templateStr string) (*HeaderFormatterImpl, error) {
	if templateStr == "" {
		return nil, fmt.Errorf("signature header template is required")
	}

	tmpl := template.New("header").Funcs(templateFuncs)

	parsed, err := tmpl.Parse(templateStr)
	if err != nil {
		return nil, fmt.Errorf("invalid signature header template %q: %w", templateStr, err)
	}

	return &HeaderFormatterImpl{template: parsed}, nil
}

// Format renders the header template. See SignatureFormatterImpl.Format for why
// execution errors are returned rather than fatal.
func (f *HeaderFormatterImpl) Format(content HeaderPayload) (string, error) {
	var buf bytes.Buffer
	if err := f.template.Execute(&buf, content); err != nil {
		return "", fmt.Errorf("signature header template execution failed: %w", err)
	}
	return buf.String(), nil
}

type HmacAlgo struct {
	name string
	hash func() hash.Hash
}

func NewHmacSHA256() *HmacAlgo {
	return &HmacAlgo{
		name: "hmac-sha256",
		hash: sha256.New,
	}
}

func NewHmacSHA1() *HmacAlgo {
	return &HmacAlgo{
		name: "hmac-sha1",
		hash: sha1.New,
	}
}

func NewHmacMD5() *HmacAlgo {
	return &HmacAlgo{
		name: "hmac-md5",
		hash: md5.New,
	}
}

func (h *HmacAlgo) Name() string {
	return h.name
}

func (h *HmacAlgo) Sign(key string, content string, encoder SignatureEncoder) string {
	mac := hmac.New(h.hash, []byte(key))
	mac.Write([]byte(content))
	return encoder.Encode(mac.Sum(nil))
}

func (h *HmacAlgo) Verify(key string, content string, signature string, encoder SignatureEncoder) bool {
	expectedSignature := h.Sign(key, content, encoder)
	return hmac.Equal([]byte(signature), []byte(expectedSignature))
}

type SignatureManager struct {
	secrets         []WebhookSecret
	algorithm       SigningAlgorithm
	encoder         SignatureEncoder
	sigFormatter    SignatureFormatter
	headerFormatter HeaderFormatter
}

type SignatureManagerOption func(*SignatureManager)

func WithAlgorithm(algo SigningAlgorithm) SignatureManagerOption {
	return func(sm *SignatureManager) {
		sm.algorithm = algo
	}
}

func WithEncoder(encoder SignatureEncoder) SignatureManagerOption {
	return func(sm *SignatureManager) {
		sm.encoder = encoder
	}
}

func WithSignatureFormatter(formatter SignatureFormatter) SignatureManagerOption {
	return func(sm *SignatureManager) {
		sm.sigFormatter = formatter
	}
}

func WithHeaderFormatter(formatter HeaderFormatter) SignatureManagerOption {
	return func(sm *SignatureManager) {
		sm.headerFormatter = formatter
	}
}

func NewSignatureManager(secrets []WebhookSecret, opts ...SignatureManagerOption) *SignatureManager {
	sm := &SignatureManager{
		secrets:   secrets,
		algorithm: NewHmacSHA256(),
		encoder:   HexEncoder{},
	}

	for _, opt := range opts {
		opt(sm)
	}

	// Formatters must be provided explicitly — no hidden defaults
	if sm.sigFormatter == nil {
		panic("signature content formatter is required — use WithSignatureFormatter()")
	}
	if sm.headerFormatter == nil {
		panic("signature header formatter is required — use WithHeaderFormatter()")
	}

	return sm
}

func (sm *SignatureManager) GenerateSignatures(content SignaturePayload) ([]string, error) {
	return sm.generateSignatures(content, nil)
}

// generateSignatures signs content. rawBody, when not nil, is the request body
// as bytes; it is signed in place of content.Body where the template allows,
// so the body is never copied. It is a separate argument because a template
// printing the whole payload would also print any field added to it.
func (sm *SignatureManager) generateSignatures(content SignaturePayload, rawBody []byte) ([]string, error) {
	if len(sm.secrets) == 0 {
		return nil, nil
	}
	keys := sm.signingKeys(time.Now())

	if f, algo, ok := pieceSigner(sm.sigFormatter, sm.algorithm); ok {
		if rawBody == nil {
			rawBody = []byte(content.Body)
		}
		return f.sign(content, rawBody, algo, keys, sm.encoder)
	}

	formattedContent, err := sm.sigFormatter.Format(content)
	if err != nil {
		return nil, err
	}
	var signatures []string
	for _, key := range keys {
		signatures = append(signatures, sm.algorithm.Sign(key, formattedContent, sm.encoder))
	}
	return signatures, nil
}

// pieceSigner reports whether content is signed piece by piece, which needs
// the built-in formatter with a template that splits into pieces and the
// built-in HMAC. Anything else renders the template, reading Body.
func pieceSigner(formatter SignatureFormatter, algorithm SigningAlgorithm) (*SignatureFormatterImpl, *HmacAlgo, bool) {
	f, ok := formatter.(*SignatureFormatterImpl)
	if !ok || f.pieces == nil {
		return nil, nil, false
	}
	algo, ok := algorithm.(*HmacAlgo)
	if !ok {
		return nil, nil, false
	}
	return f, algo, true
}

// templateSkipsBody reports whether tmpl renders without reading Body: only
// literal text, comments and actions that read EventID, Topic and Timestamp.
// Any other construct counts as reading it.
func templateSkipsBody(tmpl *template.Template) bool {
	if tmpl.Tree == nil || tmpl.Tree.Root == nil {
		return false
	}
	for _, node := range tmpl.Tree.Root.Nodes {
		switch n := node.(type) {
		case *parse.TextNode, *parse.CommentNode:
		case *parse.ActionNode:
			if !pipeSkipsBody(n.Pipe) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// signingKeys returns the keys to sign with, newest secret first: the latest
// secret unless it has been invalidated, then older secrets until their
// InvalidAt, or for 24 hours after creation when they have none.
func (sm *SignatureManager) signingKeys(now time.Time) []string {
	// Sort secrets by creation date, newest first
	sortedSecrets := make([]WebhookSecret, len(sm.secrets))
	copy(sortedSecrets, sm.secrets)
	sort.Slice(sortedSecrets, func(i, j int) bool {
		return sortedSecrets[i].CreatedAt.After(sortedSecrets[j].CreatedAt)
	})

	var keys []string

	// Check if latest secret is valid
	latestSecret := sortedSecrets[0]
	if latestSecret.InvalidAt == nil || now.Before(*latestSecret.InvalidAt) {
		keys = append(keys, latestSecret.Key)
	}

	// Add valid non-latest secrets
	for _, secret := range sortedSecrets[1:] {
		// Check InvalidAt first if it exists
		if secret.InvalidAt != nil {
			if now.After(*secret.InvalidAt) {
				continue
			}
		} else {
			// Fall back to 24-hour window check
			if now.Sub(secret.CreatedAt) >= 24*time.Hour {
				continue
			}
		}
		keys = append(keys, secret.Key)
	}
	return keys
}

func (sm *SignatureManager) GenerateSignatureHeader(content SignaturePayload) (string, error) {
	return sm.generateSignatureHeader(content, nil)
}

func (sm *SignatureManager) generateSignatureHeader(content SignaturePayload, rawBody []byte) (string, error) {
	signatures, err := sm.generateSignatures(content, rawBody)
	if err != nil {
		return "", err
	}
	if len(signatures) == 0 {
		return "", nil
	}
	return sm.headerFormatter.Format(HeaderPayload{
		EventID:    content.EventID,
		Topic:      content.Topic,
		Timestamp:  content.Timestamp,
		Signatures: signatures,
	})
}

// VerifySignature reports whether signature matches key. It returns false when
// the content template fails to render, since no signature can be verified.
func (sm *SignatureManager) VerifySignature(signature, key string, content SignaturePayload) bool {
	formattedContent, err := sm.sigFormatter.Format(content)
	if err != nil {
		return false
	}
	return sm.algorithm.Verify(key, formattedContent, signature, sm.encoder)
}
