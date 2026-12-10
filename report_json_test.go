package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

// fillTainted sets every exported, json-visible field reachable from v to a
// non-zero value: strings (and string-kind types, map keys included) get
// taint, slices one element, maps one entry, pointers are allocated, bools
// are true and numbers 1. It is the oracle for "the whole report": a field
// added to the report tomorrow is filled without anyone listing it here.
func fillTainted(v reflect.Value, taint string) {
	switch v.Kind() {
	case reflect.String:
		v.SetString(taint)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1)
	case reflect.Ptr:
		v.Set(reflect.New(v.Type().Elem()))
		fillTainted(v.Elem(), taint)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillTainted(v.Index(0), taint)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		k := reflect.New(v.Type().Key()).Elem()
		fillTainted(k, taint)
		e := reflect.New(v.Type().Elem()).Elem()
		fillTainted(e, taint)
		m.SetMapIndex(k, e)
		v.Set(m)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if !f.IsExported() || f.Tag.Get("json") == "-" {
				continue
			}
			fillTainted(v.Field(i), taint)
		}
	}
}

// Everything the report writer emits is terminal-safe: the report is filled
// with a taint that carries an ESC sequence, a bidi override, a zero-width
// space, a C1 control, a CR, a newline and a tab, written through
// marshalReport, and must decode to the same report filled with
// terminalSafe(taint): every string, key, list entry and map key, and
// nothing else lost on the way (a field a custom marshaller drops shows up as
// a difference).
//
// Mutation: make marshalReport return the bare json.MarshalIndent bytes (skip
// sanitiseJSON) and every tainted field comes back raw; a custom MarshalJSON
// on a report type that omits a field fails the same comparison.
func TestReportJSONRoundTripsSanitised(t *testing.T) {
	const taint = "\x1b[31mA‮B​\u009b\r\nC\tD"
	in, want := &report{}, &report{}
	fillTainted(reflect.ValueOf(in).Elem(), taint)
	fillTainted(reflect.ValueOf(want).Elem(), terminalSafe(taint))
	if want.Error != "[31mAB\nC\tD" {
		t.Fatalf("the oracle's sanitised taint is %q", want.Error)
	}
	b, err := marshalReport(in)
	if err != nil {
		t.Fatal(err)
	}
	got := &report{}
	if err := json.Unmarshal(b, got); err != nil {
		t.Fatalf("the report does not decode: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		gj, _ := json.MarshalIndent(got, "", "  ")
		wj, _ := json.MarshalIndent(want, "", "  ")
		t.Errorf("decoded report differs from the sanitised fill\n got: %s\nwant: %s", gj, wj)
	}
}
