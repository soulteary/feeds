package feeds

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Extension is a namespace-aware XML element. Names use namespace URIs in
// Space and unprefixed local names in Local. Prefix optionally selects an output
// prefix; otherwise encoding/xml chooses the namespace representation.
type Extension struct {
	Prefix  string `json:"-"` // Optional output prefix hint; not retained by decoding.
	XMLName xml.Name
	Attrs   []xml.Attr
	Content []ExtensionContent
}

// ExtensionContent preserves the order of text, child elements, and comments.
// Set only one field per content item. Text is ordinary text, not raw XML.
type ExtensionContent struct {
	Text    string
	Element *Extension
	Comment string
}

func validExtensionName(name xml.Name) bool {
	if name.Local == "" || strings.ContainsAny(name.Local, ": \t\r\n<>/&=\"'") {
		return false
	}
	// Most extension names are ASCII. Validate those without allocating an
	// XML decoder; retain the established decoder rules for all other names.
	if validASCIIExtensionName(name.Local) {
		return true
	}
	_, err := xml.NewDecoder(strings.NewReader("<" + name.Local + "/>")).Token()
	return err == nil
}

func validASCIIExtensionName(local string) bool {
	for i := 0; i < len(local); i++ {
		c := local[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' {
			continue
		}
		if i > 0 && (c >= '0' && c <= '9' || c == '.' || c == '-') {
			continue
		}
		return false
	}
	return true
}

// MarshalXML emits expanded names and escapes text and attribute values.
func (x Extension) MarshalXML(e *xml.Encoder, _ xml.StartElement) error {
	if !validExtensionName(x.XMLName) || x.XMLName.Space == "http://www.w3.org/2000/xmlns/" {
		return fmt.Errorf("feeds: invalid extension element name %q", x.XMLName.Local)
	}
	start := xml.StartElement{Name: x.XMLName}
	if x.Prefix != "" {
		if x.XMLName.Space == "" || !validExtensionName(xml.Name{Local: x.Prefix}) || strings.HasPrefix(strings.ToLower(x.Prefix), "xml") {
			return fmt.Errorf("feeds: invalid extension namespace prefix %q", x.Prefix)
		}
		start.Name = xml.Name{Local: x.Prefix + ":" + x.XMLName.Local}
		start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: "xmlns:" + x.Prefix}, Value: x.XMLName.Space})
	}

	attrs, err := appendExtensionAttributes(start.Attr, x.Attrs, x.Prefix)
	if err != nil {
		return err
	}
	start.Attr = attrs
	// encoding/xml does not automatically reset an inherited default namespace
	// for unqualified elements. An explicit reset keeps nested payload names exact.
	if x.XMLName.Space == "" {
		start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: "xmlns"}, Value: ""})
	}
	var inner bytes.Buffer
	if err := encodeExtensionContent(&inner, x.Content); err != nil {
		return err
	}
	// Only encoder-generated, escaped XML enters innerxml. Keeping the payload
	// compact prevents the outer feed encoder's indentation altering mixed text.
	return e.EncodeElement(struct {
		Inner string `xml:",innerxml"`
	}{Inner: inner.String()}, start)
}

func appendExtensionAttributes(out, attrs []xml.Attr, elementPrefix string) ([]xml.Attr, error) {
	seen := make(map[xml.Name]bool)
	for _, attr := range attrs {
		if !validExtensionName(attr.Name) || attr.Name.Local == "xmlns" || attr.Name.Space == "xmlns" || attr.Name.Space == "http://www.w3.org/2000/xmlns/" {
			return nil, fmt.Errorf("feeds: extension attributes must use expanded names, not namespace declarations: %v", attr.Name)
		}
		if seen[attr.Name] {
			return nil, fmt.Errorf("feeds: duplicate extension attribute %v", attr.Name)
		}
		seen[attr.Name] = true
		if elementPrefix != "" && attr.Name.Space != "" && attr.Name.Space != "http://www.w3.org/XML/1998/namespace" {
			// Raw xmlns attributes do not register a prefix in encoding/xml's private
			// attribute-prefix table. Assign disjoint scoped prefixes to avoid clashes.
			prefix := "extattr" + strconv.Itoa(len(seen))
			if prefix == elementPrefix {
				prefix += "_"
			}
			out = append(out, xml.Attr{Name: xml.Name{Local: "xmlns:" + prefix}, Value: attr.Name.Space})
			attr.Name = xml.Name{Local: prefix + ":" + attr.Name.Local}
		}
		out = append(out, attr)
	}
	return out, nil
}

// UnmarshalXML preserves resolved names, attributes, whitespace, and content order.
// Namespace declarations are not copied: expanded names carry their meaning.
func (x *Extension) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	value := Extension{XMLName: start.Name}
	for _, attr := range start.Attr {
		if attr.Name.Space == "xmlns" || (attr.Name.Space == "" && attr.Name.Local == "xmlns") {
			continue
		}
		value.Attrs = append(value.Attrs, attr)
	}
	for {
		token, err := d.Token()
		if err != nil {
			return err
		}
		switch token := token.(type) {
		case xml.StartElement:
			child := new(Extension)
			if err := d.DecodeElement(child, &token); err != nil {
				return err
			}
			value.Content = append(value.Content, ExtensionContent{Element: child})
		case xml.CharData:
			// Coalesce adjacent text tokens, whose boundaries depend on decoder buffering.
			if len(value.Content) > 0 && value.Content[len(value.Content)-1].Element == nil && value.Content[len(value.Content)-1].Comment == "" {
				value.Content[len(value.Content)-1].Text += string(token)
			} else {
				value.Content = append(value.Content, ExtensionContent{Text: string(token)})
			}
		case xml.Comment:
			value.Content = append(value.Content, ExtensionContent{Comment: string(token)})
		case xml.EndElement:
			*x = value
			return nil
		default:
			return fmt.Errorf("feeds: unsupported XML token %T in extension", token)
		}
	}
}

func validateExtensions(extensions []Extension, native string) error {
	for _, extension := range extensions {
		if native == "" && extension.XMLName.Space == ns && extension.XMLName.Local == "link" {
			return fmt.Errorf("feeds: use RssFeed.AtomLinks for Atom link elements")
		}
		if extension.XMLName.Space == "" || extension.XMLName.Space == native {
			return fmt.Errorf("feeds: top-level XML extension %q requires a foreign namespace URI", extension.XMLName.Local)
		}
	}
	return nil
}

// extensionTokenReader filters only foreign direct children. Nested native
// elements keep streaming through their own existing decoders.
type extensionTokenReader struct {
	decoder    *xml.Decoder
	start      *xml.StartElement
	depth      int
	native     string
	rss        bool
	content    bool
	extensions []Extension
	done       bool
}

func (r *extensionTokenReader) Token() (xml.Token, error) {
	if r.start != nil {
		start := *r.start
		r.start = nil
		r.depth = 1
		return start, nil
	}
	if r.done {
		return nil, io.EOF
	}
	for {
		token, err := r.decoder.Token()
		if err != nil {
			return nil, err
		}
		switch t := token.(type) {
		case xml.StartElement:
			if r.depth == 1 && r.isForeign(t.Name) {
				var extension Extension
				if err := r.decoder.DecodeElement(&extension, &t); err != nil {
					return nil, err
				}
				r.extensions = append(r.extensions, extension)
				continue
			}
			r.depth++
		case xml.EndElement:
			r.depth--
			if r.depth == 0 {
				r.done = true
			}
		}
		return token, nil
	}
}

func (r *extensionTokenReader) isForeign(name xml.Name) bool {
	if r.rss && ((name.Space == ns && name.Local == "link") || (r.content && name.Space == rssContentNamespace && name.Local == "encoded")) {
		return false
	}
	return name.Space != "" && name.Space != r.native
}

// Decode foreign children before the legacy decoder can confuse a foreign
// element named title/link/category with an existing unqualified field.
func decodeExtensions(d *xml.Decoder, start xml.StartElement, value interface{}, native string, rss bool) ([]Extension, error) {
	reader := &extensionTokenReader{decoder: d, start: &start, native: native, rss: rss, content: rss && start.Name.Local == "item"}
	decoder := xml.NewTokenDecoder(reader)
	if err := decoder.Decode(value); err != nil {
		return nil, err
	}
	return reader.extensions, nil
}

// extensionTextWriter preserves the short-write error previously supplied by
// the XML encoder's buffered writer, including writers returning no error.
type extensionTextWriter struct{ io.Writer }

func (w extensionTextWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n != len(p) && err == nil {
		err = io.ErrShortWrite
	}
	return n, err
}

// encodeExtensionContent keeps mixed content compact and propagates I/O errors.
func encodeExtensionContent(w io.Writer, content []ExtensionContent) error {
	if len(content) == 0 {
		return nil
	}
	// EscapeText and EncodeToken(CharData) differ in newline spelling. Keep
	// newline-bearing text on the existing encoder path for byte compatibility.
	if len(content) == 1 && content[0].Element == nil && content[0].Comment == "" && !strings.Contains(content[0].Text, "\n") {
		if content[0].Text == "" {
			return nil
		}
		return xml.EscapeText(extensionTextWriter{w}, []byte(content[0].Text))
	}
	compact := xml.NewEncoder(w)
	for _, part := range content {
		if err := encodeExtensionPart(compact, part); err != nil {
			return err
		}
	}
	return compact.Flush()
}

func encodeExtensionPart(e *xml.Encoder, part ExtensionContent) error {
	n := 0
	if part.Text != "" {
		n++
	}
	if part.Element != nil {
		n++
	}
	if part.Comment != "" {
		n++
	}
	if n > 1 {
		return fmt.Errorf("feeds: extension content must contain only one of text, element, or comment")
	}
	switch {
	case part.Element != nil:
		return e.Encode(*part.Element)
	case part.Comment != "":
		if strings.Contains(part.Comment, "--") || strings.HasSuffix(part.Comment, "-") {
			return fmt.Errorf("feeds: invalid XML extension comment")
		}
		return e.EncodeToken(xml.Comment(part.Comment))
	default:
		return e.EncodeToken(xml.CharData(part.Text))
	}
}
