package server

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const contentSecurityPolicy = "default-src 'self'; connect-src 'self'; img-src 'self' data:; font-src 'self'; " +
	"object-src 'none'; frame-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; " +
	"script-src-attr 'none'; style-src-attr 'unsafe-inline'; style-src 'self'; " +
	"script-src 'self'; style-src-elem 'self'"

const (
	styleNonceMarker = "__BROLLY_STYLE_NONCE__"
	styleNonceAttr   = "nonce=\"" + styleNonceMarker + "\""
	// Exact styles emitted by pinned Sonner and Radix Select; verify in a browser after dependency updates.
	dashboardStyleSources = " 'sha256-StEaX+se6YS7pqjzrzMIA0KaX9zF/8zAhvQXZAe5epY='" +
		" 'sha256-441zG27rExd4/il+NvIqyL8zFx5XmyNQtE381kSkUJk='" +
		// Sonner inserts an empty element before appending its already-authorized CSS.
		" 'sha256-47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU='"
	// RapiDoc's fixed dark theme from web/static/rapidoc.html, including its configured local fonts.
	rapidocStyleSource = "'sha256-ibQl0PhU06yklSgnJMNb4ZDtEXd8h1gZ7TM2cAU+/qU='"
)

// Only immutable, trusted build assets may be passed here; request content must never grant script permission.
func newSecureFileServer(fsys fs.FS) (http.Handler, error) {
	policies := make(map[string]string)
	noncePages := make(map[string][]byte)
	err := fs.WalkDir(fsys, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || path.Ext(name) != ".html" {
			return nil
		}
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return fmt.Errorf("read CSP asset %s: %w", name, err)
		}
		policy, err := htmlContentSecurityPolicy(data)
		if err != nil {
			return fmt.Errorf("parse CSP asset %s: %w", name, err)
		}
		if bytes.Contains(data, []byte(styleNonceAttr)) {
			noncePages[name] = data
			policy += dashboardStyleSources + " 'nonce-" + styleNonceMarker + "'"
		}
		policies["/"+name] = policy
		if path.Base(name) == "index.html" {
			policies[path.Clean("/"+path.Dir(name))] = policy
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("initialize static content security policy: %w", err)
	}
	files := http.FileServer(http.FS(fsys))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		policy := policies[path.Clean("/"+r.URL.Path)]
		if policy == "" {
			policy = contentSecurityPolicy
		}
		handler := files
		if strings.Contains(policy, styleNonceMarker) {
			nonce := rand.Text()
			policy = strings.ReplaceAll(policy, styleNonceMarker, nonce)
			handler = http.FileServer(http.FS(styleNonceFS{FS: fsys, pages: noncePages, nonce: nonce}))
		}
		w.Header().Set("Content-Security-Policy", policy)
		handler.ServeHTTP(w, r)
	}), nil
}

func htmlContentSecurityPolicy(data []byte) (string, error) {
	root, err := html.Parse(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	scripts, styles := make(map[string]struct{}), make(map[string]struct{})
	for node := range root.Descendants() {
		if node.Type != html.ElementNode {
			continue
		}
		isScript := node.DataAtom == atom.Script
		if !isScript && node.DataAtom != atom.Style {
			if node.Data == "rapi-doc" {
				styles[rapidocStyleSource] = struct{}{}
			}

			continue
		}
		if isScript && slices.ContainsFunc(node.Attr, func(attr html.Attribute) bool { return attr.Key == "src" }) {
			continue
		}
		if isScript {
			scripts[inlineNodeHash(node)] = struct{}{}
		} else {
			styles[inlineNodeHash(node)] = struct{}{}
		}
	}
	policy := strings.Replace(contentSecurityPolicy, "script-src 'self'", "script-src 'self'"+cspHashSources(scripts), 1)

	return strings.Replace(policy, "style-src-elem 'self'", "style-src-elem 'self'"+cspHashSources(styles), 1), nil
}

func inlineNodeHash(node *html.Node) string {
	var text strings.Builder
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.TextNode {
			text.WriteString(child.Data)
		}
	}
	digest := sha256.Sum256([]byte(text.String()))

	return "'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'"
}

// Preserve FileServer's redirects, HEAD and range handling while substituting only the trusted nonce attribute.
type styleNonceFS struct {
	fs.FS

	pages map[string][]byte
	nonce string
}

func (f styleNonceFS) Open(name string) (fs.File, error) {
	file, err := f.FS.Open(name)
	if err != nil {
		return nil, err
	}
	data, ok := f.pages[name]
	if !ok {
		return file, nil
	}
	info, statErr := file.Stat()
	closeErr := file.Close()
	if statErr != nil {
		return nil, statErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	data = bytes.ReplaceAll(data, []byte(styleNonceAttr), []byte("nonce=\""+f.nonce+"\""))

	return &styleNonceFile{Reader: bytes.NewReader(data), FileInfo: info}, nil
}

type styleNonceFile struct {
	*bytes.Reader
	fs.FileInfo
}

func (f *styleNonceFile) Stat() (fs.FileInfo, error) { return f, nil }
func (f *styleNonceFile) Size() int64                { return f.Reader.Size() }
func (f *styleNonceFile) Close() error               { return nil }

func cspHashSources(hashes map[string]struct{}) string {
	sources := make([]string, 0, len(hashes))
	for hash := range hashes {
		sources = append(sources, hash)
	}
	slices.Sort(sources)
	if len(sources) == 0 {
		return ""
	}

	return " " + strings.Join(sources, " ")
}
