// Copyright (c) 2026, The Garble Authors.
// See LICENSE for licensing information.

package main

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/types"
	"os"
	"strings"
)

// tinyPanicKey returns the key used to hash panic messages. It derives from the
// same seed as the obfuscated names, so a printed token cannot be matched
// against a message without knowing the build's seed.
func tinyPanicKey() uint64 {
	hi := runtimeHashWithCustomSalt([]byte("tiny panic high"))
	lo := runtimeHashWithCustomSalt([]byte("tiny panic low"))
	return uint64(hi)<<32 | uint64(lo)
}

// tinyPanicToken returns the token printed for a string panic message.
func tinyPanicToken(msg string) string {
	h := tinyPanicKey()
	for i := 0; i < len(msg); i++ {
		h ^= uint64(msg[i])
		h *= 1099511628211
	}
	return fmt.Sprintf("%016x", h)
}

// tinyPanicRuntimeSource runs before type checking so the injected runtime
// declarations and references participate in ordinary identifier obfuscation.
func tinyPanicRuntimeSource(path, basename string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	src := string(data)
	switch basename {
	case "panic.go":
		start := strings.Index(src, "func printpanics(p *_panic) {")
		if start < 0 {
			return "", fmt.Errorf("tiny panic runtime patch did not match printpanics")
		}
		endOffset := strings.Index(src[start:], "\n}\n")
		if endOffset < 0 {
			return "", fmt.Errorf("tiny panic runtime patch did not match printpanics body")
		}
		end := start + endOffset + len("\n}\n")
		src = src[:start] + `func printpanics(p *_panic) {
	// Report the panic Go prints first: the oldest one in the chain. Panics
	// raised while it unwinds only add indented lines, which tiny mode does
	// not print, and a Goexit panic prints nothing of its own.
	var first *_panic
	for q := p; q != nil; q = q.link {
		if !q.goexit {
			first = q
		}
	}
	if first == nil {
		return
	}
	garblePrintPanic(first.arg)
}
` + src[end:]
		return src, nil
	case "print.go":
		// print.go is the one runtime file whose print calls are kept, so the
		// panic diagnostic lives here rather than next to printpanics.
		src += fmt.Sprintf(`
// garblePrintPanic prints one diagnostic line for an unrecovered panic. It
// never formats the value, so user-defined formatting methods do not run.
func garblePrintPanic(v any) {
	msg, ok := v.(string)
	if !ok {
		println("panic: hidden")
		return
	}
	h := uint64(%d)
	for i := 0; i < len(msg); i++ {
		h ^= uint64(msg[i])
		h *= 1099511628211
	}
	digits := "0123456789abcdef"
	print("panic: ")
	for shift := 60; shift >= 0; shift -= 4 {
		d := byte(h>>uint(shift)) & 0xf
		print(digits[d : d+1])
	}
	print("\n")
}
`, tinyPanicKey())
		return src, nil
	}
	return src, nil
}

// tinyPanicMessage reports the compile-time string message a panic argument
// carries at run time. garblePrintPanic prints a token only when the panic
// value is a plain string, so a named string type stays hidden; boxing a
// constant into an interface keeps that dynamic type, and the reverse mapping
// needs the message for such a token just like for a direct string operand.
func tinyPanicMessage(tf *transformer, expr ast.Expr) (string, bool) {
	expr = ast.Unparen(expr)
	tv, ok := tf.info.Types[expr]
	if !ok {
		return "", false
	}
	if tv.Value != nil && tv.Value.Kind() == constant.String {
		b, ok := types.Unalias(tv.Type).(*types.Basic)
		if !ok || (b.Kind() != types.String && b.Kind() != types.UntypedString) {
			return "", false
		}
		return constant.StringVal(tv.Value), true
	}
	conv, ok := expr.(*ast.CallExpr)
	if !ok || len(conv.Args) != 1 {
		return "", false
	}
	fun, ok := tf.info.Types[ast.Unparen(conv.Fun)]
	if !ok || !fun.IsType() {
		return "", false
	}
	// A conversion to an interface boxes the operand without changing its
	// dynamic type. A type parameter reaches it per instantiation: an
	// instantiation whose dynamic type is a named string prints hidden and
	// never emits the token, so registering the message for the string
	// instantiation is safe.
	if _, ok := fun.Type.Underlying().(*types.Interface); !ok {
		return "", false
	}
	return tinyPanicMessage(tf, conv.Args[0])
}

// tinyPanicMessages finds the string message of each panic call in a package.
func tinyPanicMessages(tf *transformer, file *ast.File) map[string]string {
	msgs := make(map[string]string)
	for node := range ast.Preorder(file) {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			continue
		}
		// A parenthesized builtin callee, such as (panic)("msg"), still
		// names the panic builtin; only the parentheses around it differ.
		id, ok := ast.Unparen(call.Fun).(*ast.Ident)
		if !ok || id.Name != "panic" {
			continue
		}
		if msg, ok := tinyPanicMessage(tf, call.Args[0]); ok {
			msgs[tinyPanicToken(msg)] = msg
		}
	}
	return msgs
}
