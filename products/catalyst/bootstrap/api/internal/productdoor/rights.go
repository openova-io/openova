package productdoor

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Product is one line of the rights file: the product, the Organization that
// holds its Applications and the Environment its items are ordered in. The two
// rights themselves are the two routes; a line names no other.
type Product struct {
	Name         string `json:"name"`
	Organization string `json:"organization"`
	Environment  string `json:"environment"`
}

// Rights is the rights file: the value productDoor of the bp-catalyst-platform
// chart, which reaches the API as RightsEnv.
type Rights struct {
	Products []Product `json:"products"`
}

var (
	// productRE leaves room for "-" and a word of wordRE inside the 40
	// characters of a credential name (usercredential).
	productRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,24}[a-z0-9]$`)
	labelRE   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	wordRE    = regexp.MustCompile(`^[a-z][a-z0-9]{1,12}$`)
)

// ParseRights reads the rights file. No text and an empty list give rights to
// nobody. Anything it does not know, a product listed twice, and a product
// whose name begins with another product's name and a dash are an error, and
// the door then serves nobody: with the last one, a name such as "shop-pay"
// would belong to the product shop and to the product shop-pay.
func ParseRights(text string) (Rights, error) {
	var out Rights
	if strings.TrimSpace(text) == "" {
		return out, nil
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return Rights{}, fmt.Errorf("the rights are no {\"products\": [...]}: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Rights{}, errors.New("the rights hold data after the object")
	}
	for i, p := range out.Products {
		switch {
		case !productRE.MatchString(p.Name):
			return Rights{}, fmt.Errorf("product %q: a name is 2 to 26 lower-case letters, digits and dashes and begins with a letter", p.Name)
		case !labelRE.MatchString(p.Organization), !labelRE.MatchString(p.Environment):
			return Rights{}, fmt.Errorf("product %q: organization and environment are both required, each a DNS label", p.Name)
		}
		for _, q := range out.Products[:i] {
			if p.Name == q.Name {
				return Rights{}, fmt.Errorf("product %q is listed twice", p.Name)
			}
			if strings.HasPrefix(p.Name, q.Name+"-") || strings.HasPrefix(q.Name, p.Name+"-") {
				return Rights{}, fmt.Errorf("products %q and %q: the name of one begins with the name of the other and a dash", q.Name, p.Name)
			}
		}
	}
	return out, nil
}

// product returns the line of the product name.
func (r Rights) product(name string) (Product, bool) {
	for _, p := range r.Products {
		if p.Name == name {
			return p, true
		}
	}
	return Product{}, false
}

// owns reports whether name is the product's own: the product's name, or that
// name, a dash and one word.
func (p Product) owns(name string) bool {
	return name == p.Name || p.ownsItem(name)
}

// ownsItem reports whether name can be an item of the product: its name, a
// dash and one word. The bare name is the product's own Application.
func (p Product) ownsItem(name string) bool {
	word, ok := strings.CutPrefix(name, p.Name+"-")
	return ok && wordRE.MatchString(word)
}
