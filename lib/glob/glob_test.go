package glob

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStringToRegexp(t *testing.T) {
	for _, test := range []struct {
		in    string
		want  string
		error string
	}{
		{``, ``, ``},
		{`potato`, `potato`, ``},
		{`potato,sausage`, `potato,sausage`, ``},
		{`/potato`, `/potato`, ``},
		{`potato?sausage`, `potato.sausage`, ``},
		{`potat[oa]`, `potat[oa]`, ``},
		{`potat[a-z]or`, `potat[a-z]or`, ``},
		{`potat[[:alpha:]]or`, `potat[[:alpha:]]or`, ``},
		{`potat[!oa]`, `potat[^oa]`, ``},
		{`potat[![:alpha:]]or`, `potat[^[:alpha:]]or`, ``},
		{`potat[a!]`, `potat[a!]`, ``},
		{`potat[!]`, ``, `empty character class`},
		{`potat[^oa]`, `potat[^oa]`, ``},
		{`potat[^[:alpha:]]or`, `potat[^[:alpha:]]or`, ``},
		{`potat[a^]`, `potat[a^]`, ``},
		{`potat[^]`, ``, `empty character class`},
		{`'.' '+' '(' ')' '|' '^' '$'`, `'\.' '\+' '\(' '\)' '\|' '\^' '\$'`, ``},
		{`*.jpg`, `.*\.jpg`, ``},
		{`a{b,c,d}e`, `a(b|c|d)e`, ``},
		{`a{b,{c,d}}e`, `a(b|(c|d))e`, ``},
		{`{a,{b,c},{d,{e,f}}}`, `(a|(b|c)|(d|(e|f)))`, ``},
		{`potato**`, ``, `too many stars`},
		{`potato**sausage`, ``, `too many stars`},
		{`*.p[lm]`, `.*\.p[lm]`, ``},
		{`[\[\]]`, `[\[\]]`, ``},
		{`***potato`, ``, `too many stars`},
		{`***`, ``, `too many stars`},
		{`ab]c`, ``, `mismatched ']'`},
		{`ab[c`, ``, `mismatched '[' and ']'`},
		{`ab{x{cd`, ``, `mismatched '{' and '}'`},
		{`ab{}}cd`, ``, `mismatched '{' and '}'`},
		{`ab}c`, ``, `mismatched '{' and '}'`},
		{`ab{c`, ``, `mismatched '{' and '}'`},
		{`*.{jpg,png,gif}`, `.*\.(jpg|png|gif)`, ``},
		{`[a--b]`, ``, `bad glob pattern`},
		{`a\*b`, `a\*b`, ``},
		{`a\\b`, `a\\b`, ``},
		{`a{{.*}}b`, `a(.*)b`, ``},
		{`a{{.*}`, ``, `mismatched '{{' and '}}'`},
		{`{{regexp}}`, `(regexp)`, ``},
		{`\{{{regexp}}`, `\{(regexp)`, ``},
		{`/{{regexp}}`, `/(regexp)`, ``},
		{`/{{\d{8}}}`, `/(\d{8})`, ``},
		{`/{{\}}}`, `/(\})`, ``},
		{`{{(?i)regexp}}`, `((?i)regexp)`, ``},
	} {
		for _, ignoreCase := range []bool{false, true} {
			for _, addAnchors := range []bool{false, true} {
				gotRe, err := StringToRegexp(test.in, addAnchors, ignoreCase)
				if test.error == "" {
					require.NoError(t, err, test.in)
					prefix := ""
					suffix := ""
					if ignoreCase {
						prefix += "(?i)"
					}
					if addAnchors {
						prefix += "^"
						suffix += "$"
					}
					got := gotRe.String()
					assert.Equal(t, prefix+test.want+suffix, got, test.in)
				} else {
					require.Error(t, err, test.in)
					assert.Contains(t, err.Error(), test.error, test.in)
					assert.Nil(t, gotRe)
				}
			}
		}
	}
}

func TestPathToRegexp(t *testing.T) {
	for _, test := range []struct {
		in    string
		want  string
		error string
	}{
		{``, `(^|/)$`, ``},
		{`potato`, `(^|/)potato$`, ``},
		{`potato,sausage`, `(^|/)potato,sausage$`, ``},
		{`/potato`, `^potato$`, ``},
		{`potato?sausage`, `(^|/)potato[^/]sausage$`, ``},
		{`potat[oa]`, `(^|/)potat[oa]$`, ``},
		{`potat[a-z]or`, `(^|/)potat[a-z]or$`, ``},
		{`potat[[:alpha:]]or`, `(^|/)potat[[:alpha:]]or$`, ``},
		{`potat[!oa]`, `(^|/)potat[^/oa]$`, ``},
		{`potat[![:alpha:]]or`, `(^|/)potat[^/[:alpha:]]or$`, ``},
		{`potat[a!]`, `(^|/)potat[a!]$`, ``},
		{`potat[!]`, ``, `empty character class`},
		{`potat[^oa]`, `(^|/)potat[^/oa]$`, ``},
		{`potat[^[:alpha:]]or`, `(^|/)potat[^/[:alpha:]]or$`, ``},
		{`potat[a^]`, `(^|/)potat[a^]$`, ``},
		{`potat[^]`, ``, `empty character class`},
		{`'.' '+' '(' ')' '|' '^' '$'`, `(^|/)'\.' '\+' '\(' '\)' '\|' '\^' '\$'$`, ``},
		{`*.jpg`, `(^|/)[^/]*\.jpg$`, ``},
		{`a{b,c,d}e`, `(^|/)a(b|c|d)e$`, ``},
		{`a{b,{c,d}}e`, `(^|/)a(b|(c|d))e$`, ``},
		{`{a,b/{c,d}/**}`, `(^|/)(a|b/(c|d)/.*)$`, ``},
		{`potato**`, `(^|/)potato.*$`, ``},
		{`potato**sausage`, `(^|/)potato.*sausage$`, ``},
		{`*.p[lm]`, `(^|/)[^/]*\.p[lm]$`, ``},
		{`[\[\]]`, `(^|/)[\[\]]$`, ``},
		{`***potato`, ``, `too many stars`},
		{`***`, ``, `too many stars`},
		{`ab]c`, ``, `mismatched ']'`},
		{`ab[c`, ``, `mismatched '[' and ']'`},
		{`ab{x{cd`, ``, `mismatched '{' and '}'`},
		{`ab{}}cd`, ``, `mismatched '{' and '}'`},
		{`ab}c`, ``, `mismatched '{' and '}'`},
		{`ab{c`, ``, `mismatched '{' and '}'`},
		{`*.{jpg,png,gif}`, `(^|/)[^/]*\.(jpg|png|gif)$`, ``},
		{`[a--b]`, ``, `bad glob pattern`},
		{`a\*b`, `(^|/)a\*b$`, ``},
		{`a\\b`, `(^|/)a\\b$`, ``},
		{`a{{.*}}b`, `(^|/)a(.*)b$`, ``},
		{`a{{.*}`, ``, `mismatched '{{' and '}}'`},
		{`{{regexp}}`, `(^|/)(regexp)$`, ``},
		{`\{{{regexp}}`, `(^|/)\{(regexp)$`, ``},
		{`/{{regexp}}`, `^(regexp)$`, ``},
		{`/{{\d{8}}}`, `^(\d{8})$`, ``},
		{`/{{\}}}`, `^(\})$`, ``},
		{`{{(?i)regexp}}`, `(^|/)((?i)regexp)$`, ``},
	} {
		for _, ignoreCase := range []bool{false, true} {
			gotRe, err := PathToRegexp(test.in, ignoreCase)
			if test.error == "" {
				require.NoError(t, err, test.in)
				prefix := ""
				if ignoreCase {
					prefix = "(?i)"
				}
				got := gotRe.String()
				assert.Equal(t, prefix+test.want, got, test.in)
			} else {
				require.Error(t, err, test.in)
				assert.Contains(t, err.Error(), test.error, test.in)
				assert.Nil(t, gotRe)
			}
		}
	}
}
