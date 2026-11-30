//go:build js && wasm

// Command go-borrow-wasm exposes the playground checker to JavaScript.
//
// After the module starts, it defines a global goBorrow object:
//
//	goBorrow.init(bundle: Uint8Array): string[]  // load export data; returns importable packages
//	goBorrow.check(src: string, opts?: {strictDrops?: boolean}): string  // JSON playground.Result
package main

import (
	"encoding/json"
	"syscall/js"

	"github.com/uhvesta/go-borrow/playground"
)

func main() {
	var bundle *playground.Bundle

	api := js.Global().Get("Object").New()
	api.Set("init", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			panic("goBorrow.init: missing bundle")
		}
		data := make([]byte, args[0].Get("length").Int())
		js.CopyBytesToGo(data, args[0])
		b, err := playground.OpenBundle(data)
		if err != nil {
			panic(err.Error())
		}
		bundle = b
		pkgs := b.Packages()
		out := make([]any, len(pkgs))
		for i, p := range pkgs {
			out[i] = p
		}
		return js.ValueOf(out)
	}))
	api.Set("check", js.FuncOf(func(_ js.Value, args []js.Value) any {
		var res playground.Result
		switch {
		case bundle == nil:
			res.InternalError = "goBorrow.check called before goBorrow.init"
		case len(args) < 1:
			res.InternalError = "goBorrow.check: missing source"
		default:
			var opts playground.Options
			if len(args) > 1 && args[1].Type() == js.TypeObject {
				if v := args[1].Get("strictDrops"); v.Type() == js.TypeBoolean {
					opts.StrictDrops = v.Bool()
				}
			}
			res = bundle.Check(args[0].String(), opts)
		}
		out, err := json.Marshal(res)
		if err != nil {
			return `{"internalError":"encode result"}`
		}
		return string(out)
	}))
	js.Global().Set("goBorrow", api)

	select {}
}
