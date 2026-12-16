//go:build ignore

// Single Wire Schema IDL generator for Go (internal/kernel/helperwire) and
// Rust (cmd/goby-media-worker/crates/goby-helper-wire).
//
// Run from anywhere inside the repository:
//
//	go run ./scripts/gen-helperwire.go
//	go run ./scripts/gen-helperwire.go --check
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	schemaRelPath     = "internal/kernel/helperwire/schema.json"
	goOutRelPath      = "internal/kernel/helperwire/wire_types_gen.go"
	goJobSpecsRelPath = "internal/kernel/helperwire/job_specs_gen.go"
	rsOutRelPath      = "cmd/goby-media-worker/crates/goby-helper-wire/src/wire_types_gen.rs"
	rsJobSpecsRelPath = "cmd/goby-media-worker/crates/goby-helper-wire/src/job_specs_gen.rs"
)

type wireSchema struct {
	Version         int           `json:"version"`
	Constants       wireConstants `json:"constants"`
	MessageFields   []wireField   `json:"message_fields"`
	HelloPayload    []wireField   `json:"hello_payload"`
	ReadyPayload    []wireField   `json:"ready_payload"`
	SegmentWindow   []wireField   `json:"segment_window"`
	JobStartPayload []wireField   `json:"job_start_payload"`
	JobSpecs        []wireStruct  `json:"job_specs"`
	JobResults      []wireStruct  `json:"job_results"`
}

type wireStruct struct {
	GoName   string      `json:"go_name"`
	RustName string      `json:"rust_name"`
	Doc      string      `json:"doc"`
	RustNoEq bool        `json:"rust_no_eq"`
	Fields   []wireField `json:"fields"`
}

type wireConstants struct {
	Ops      []wireConst `json:"ops"`
	Lanes    []wireConst `json:"lanes"`
	JobKinds []wireConst `json:"job_kinds"`
	FDRoles  []wireConst `json:"fd_roles"`
	Framing  []wireConst `json:"framing"`
}

type wireConst struct {
	Go    string `json:"go"`
	Rust  string `json:"rust"`
	Value string `json:"value"`
}

type wireField struct {
	Go           string `json:"go"`
	JSON         string `json:"json"`
	GoType       string `json:"go_type"`
	RustType     string `json:"rust_type"`
	OmitEmpty    bool   `json:"omit_empty"`
	RustOption   bool   `json:"rust_option"`
	RustSkipZero bool   `json:"rust_skip_zero"`
	RustDefault  string `json:"rust_default"`
	RustSkipIf   string `json:"rust_skip_if"`
}

func main() {
	checkOnly := flag.Bool("check", false, "verify generated files match schema without writing")
	flag.Parse()

	root, err := findRepoRoot()
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen-helperwire: %v\n", err)
		os.Exit(1)
	}

	rawSchema, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(schemaRelPath)))
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen-helperwire: read %s: %v\n", schemaRelPath, err)
		os.Exit(1)
	}
	var schema wireSchema
	if err := json.Unmarshal(rawSchema, &schema); err != nil {
		fmt.Fprintf(os.Stderr, "gen-helperwire: parse %s: %v\n", schemaRelPath, err)
		os.Exit(1)
	}
	if err := validateSchema(schema); err != nil {
		fmt.Fprintf(os.Stderr, "gen-helperwire: invalid schema: %v\n", err)
		os.Exit(1)
	}

	goBytes, err := emitGo(schema)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen-helperwire: emit Go: %v\n", err)
		os.Exit(1)
	}
	goJobSpecsBytes, err := emitGoJobSpecs(schema)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gen-helperwire: emit Go job specs: %v\n", err)
		os.Exit(1)
	}
	rsBytes := emitRust(schema)
	rsJobSpecsBytes := emitRustJobSpecs(schema)

	targets := []struct {
		relPath string
		content []byte
	}{
		{relPath: goOutRelPath, content: goBytes},
		{relPath: goJobSpecsRelPath, content: goJobSpecsBytes},
		{relPath: rsOutRelPath, content: rsBytes},
		{relPath: rsJobSpecsRelPath, content: rsJobSpecsBytes},
	}

	if *checkOnly {
		failed := false
		for _, tgt := range targets {
			full := filepath.Join(root, filepath.FromSlash(tgt.relPath))
			actual, rerr := os.ReadFile(full)
			if rerr != nil {
				fmt.Fprintf(os.Stderr, "gen-helperwire: missing %s: %v\n", tgt.relPath, rerr)
				failed = true
				continue
			}
			if !bytes.Equal(actual, tgt.content) {
				fmt.Fprintf(os.Stderr, "gen-helperwire: %s out of sync (%s); run: go run ./scripts/gen-helperwire.go\n",
					tgt.relPath, firstLineDiff(actual, tgt.content))
				failed = true
			}
		}
		if failed {
			os.Exit(1)
		}
		return
	}

	for _, tgt := range targets {
		full := filepath.Join(root, filepath.FromSlash(tgt.relPath))
		if err := os.WriteFile(full, tgt.content, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "gen-helperwire: write %s: %v\n", tgt.relPath, err)
			os.Exit(1)
		}
		fmt.Printf("generated %s (%d bytes)\n", tgt.relPath, len(tgt.content))
	}
}

func validateSchema(s wireSchema) error {
	if s.Version != 1 {
		return fmt.Errorf("unsupported schema version %d", s.Version)
	}
	checkConsts := func(group string, items []wireConst) error {
		seenGo := make(map[string]struct{}, len(items))
		seenRs := make(map[string]struct{}, len(items))
		seenVal := make(map[string]struct{}, len(items))
		for _, c := range items {
			if c.Go == "" || c.Rust == "" || c.Value == "" {
				return fmt.Errorf("%s: empty constant entry %+v", group, c)
			}
			if _, dup := seenGo[c.Go]; dup {
				return fmt.Errorf("%s: duplicate Go const %q", group, c.Go)
			}
			if _, dup := seenRs[c.Rust]; dup {
				return fmt.Errorf("%s: duplicate Rust const %q", group, c.Rust)
			}
			if _, dup := seenVal[c.Value]; dup {
				return fmt.Errorf("%s: duplicate value %q", group, c.Value)
			}
			seenGo[c.Go] = struct{}{}
			seenRs[c.Rust] = struct{}{}
			seenVal[c.Value] = struct{}{}
		}
		return nil
	}
	for _, g := range []struct {
		name  string
		items []wireConst
	}{
		{"ops", s.Constants.Ops},
		{"lanes", s.Constants.Lanes},
		{"job_kinds", s.Constants.JobKinds},
		{"fd_roles", s.Constants.FDRoles},
		{"framing", s.Constants.Framing},
	} {
		if err := checkConsts(g.name, g.items); err != nil {
			return err
		}
	}

	checkFields := func(name string, fields []wireField, requireRust bool) error {
		seenJSON := make(map[string]struct{}, len(fields))
		seenGo := make(map[string]struct{}, len(fields))
		for _, f := range fields {
			if f.Go == "" || f.JSON == "" || f.GoType == "" {
				return fmt.Errorf("%s: incomplete field %+v", name, f)
			}
			if requireRust && f.RustType == "" {
				return fmt.Errorf("%s: field %q missing rust_type", name, f.JSON)
			}
			if _, dup := seenJSON[f.JSON]; dup {
				return fmt.Errorf("%s: duplicate JSON field %q", name, f.JSON)
			}
			if _, dup := seenGo[f.Go]; dup {
				return fmt.Errorf("%s: duplicate Go field %q", name, f.Go)
			}
			seenJSON[f.JSON] = struct{}{}
			seenGo[f.Go] = struct{}{}
		}
		return nil
	}
	if err := checkFields("message_fields", s.MessageFields, false); err != nil {
		return err
	}
	if err := checkFields("hello_payload", s.HelloPayload, true); err != nil {
		return err
	}
	if err := checkFields("ready_payload", s.ReadyPayload, false); err != nil {
		return err
	}
	if err := checkFields("segment_window", s.SegmentWindow, true); err != nil {
		return err
	}
	if err := checkFields("job_start_payload", s.JobStartPayload, true); err != nil {
		return err
	}

	seenGoType := map[string]struct{}{
		"Message":         {},
		"ReadyPayload":    {},
		"SegmentWindow":   {},
		"JobStartPayload": {},
	}
	seenRsType := map[string]struct{}{
		"HelloPayload":    {},
		"SegmentWindow":   {},
		"JobStartPayload": {},
		"IncomingMessage": {},
		"OutgoingMessage": {},
	}
	checkStructs := func(group string, structs []wireStruct) error {
		for _, st := range structs {
			if st.GoName == "" || st.RustName == "" || len(st.Fields) == 0 {
				return fmt.Errorf("%s: incomplete struct %+v", group, st)
			}
			if _, dup := seenGoType[st.GoName]; dup {
				return fmt.Errorf("%s: duplicate Go struct %q", group, st.GoName)
			}
			if _, dup := seenRsType[st.RustName]; dup {
				return fmt.Errorf("%s: duplicate Rust struct %q", group, st.RustName)
			}
			seenGoType[st.GoName] = struct{}{}
			seenRsType[st.RustName] = struct{}{}
			if err := checkFields(group+"."+st.GoName, st.Fields, true); err != nil {
				return err
			}
			for _, f := range st.Fields {
				switch f.RustSkipIf {
				case "", "option_none", "string_empty", "zero_i32", "false":
				default:
					return fmt.Errorf("%s.%s.%s: unknown rust_skip_if %q", group, st.GoName, f.JSON, f.RustSkipIf)
				}
			}
		}
		return nil
	}
	if err := checkStructs("job_specs", s.JobSpecs); err != nil {
		return err
	}
	if err := checkStructs("job_results", s.JobResults); err != nil {
		return err
	}
	return nil
}

func emitGo(s wireSchema) ([]byte, error) {
	var b strings.Builder
	b.WriteString("// Code generated by scripts/gen-helperwire.go from internal/kernel/helperwire/schema.json. DO NOT EDIT.\n\n")
	b.WriteString("package helperwire\n\n")
	b.WriteString("import \"encoding/json\"\n\n")

	writeGoConsts := func(comment string, items []wireConst) {
		b.WriteString("// " + comment + "\nconst (\n")
		for _, c := range items {
			fmt.Fprintf(&b, "\t%s = %q\n", c.Go, c.Value)
		}
		b.WriteString(")\n\n")
	}

	writeGoConsts("Operation discriminator constants for the JSON tagged envelope (\"op\").", s.Constants.Ops)
	writeGoConsts("Pool lane constants isolating interactive playback from background media work.", s.Constants.Lanes)
	writeGoConsts("Job kind constants dispatched via OpRun.", s.Constants.JobKinds)
	writeGoConsts("File descriptor role constants carried in Message.FDs.", s.Constants.FDRoles)
	writeGoConsts("Structured output framing constants carried in JobStartPayload.OutputFraming.", s.Constants.Framing)

	writeGoStruct := func(comment, name string, fields []wireField) {
		b.WriteString("// " + comment + "\n")
		fmt.Fprintf(&b, "type %s struct {\n", name)
		for _, f := range fields {
			tag := f.JSON
			if f.OmitEmpty {
				tag += ",omitempty"
			}
			fmt.Fprintf(&b, "\t%s %s `json:%q`\n", f.Go, f.GoType, tag)
		}
		b.WriteString("}\n\n")
	}

	writeGoStruct("Message is the JSON tagged envelope exchanged on the control socketpair.", "Message", s.MessageFields)
	writeGoStruct("ReadyPayload is emitted by the helper once its persistent GPU/libav context is warm.", "ReadyPayload", s.ReadyPayload)
	writeGoStruct("SegmentWindow describes one variable-duration target segment boundary [StartMS, EndMS).", "SegmentWindow", s.SegmentWindow)
	writeGoStruct("JobStartPayload describes one windowed CMAF transcode request executed on a warm helper.", "JobStartPayload", s.JobStartPayload)

	b.WriteString("// ReadyPayload extracts a ReadyPayload view from a ready Message.\n")
	b.WriteString("func (m Message) ReadyPayload() ReadyPayload {\n")
	b.WriteString("\treturn ReadyPayload{\n")
	for _, f := range s.ReadyPayload {
		if f.GoType == "[]string" {
			fmt.Fprintf(&b, "\t\t%s: append([]string(nil), m.%s...),\n", f.Go, f.Go)
		} else {
			fmt.Fprintf(&b, "\t\t%s: m.%s,\n", f.Go, f.Go)
		}
	}
	b.WriteString("\t}\n")
	b.WriteString("}\n")

	formatted, err := format.Source([]byte(b.String()))
	if err != nil {
		return nil, fmt.Errorf("gofmt: %w\n%s", err, b.String())
	}
	return formatted, nil
}

func emitRust(s wireSchema) []byte {
	var b strings.Builder
	b.WriteString("// Code generated by scripts/gen-helperwire.go from internal/kernel/helperwire/schema.json. DO NOT EDIT.\n\n")
	b.WriteString("use serde::{Deserialize, Deserializer, Serialize};\n")
	b.WriteString("use serde_json::value::RawValue;\n\n")

	writeRustConsts := func(comment string, items []wireConst) {
		b.WriteString("// " + comment + "\n")
		for _, c := range items {
			fmt.Fprintf(&b, "pub const %s: &str = %q;\n", c.Rust, c.Value)
		}
		b.WriteString("\n")
	}

	writeRustConsts("Operation discriminator constants for the JSON tagged envelope (\"op\").", s.Constants.Ops)
	writeRustConsts("Pool lane constants isolating interactive playback from background media work.", s.Constants.Lanes)
	writeRustConsts("Job kind constants dispatched via OP_RUN.", s.Constants.JobKinds)
	writeRustConsts("File descriptor role constants carried in Message.FDs.", s.Constants.FDRoles)
	writeRustConsts("Structured output framing constants carried in JobStartPayload.output_framing.", s.Constants.Framing)

	b.WriteString(`pub fn deserialize_null_default<'de, D, T>(deserializer: D) -> Result<T, D::Error>
where
    T: Default + Deserialize<'de>,
    D: Deserializer<'de>,
{
    Ok(Option::<T>::deserialize(deserializer)?.unwrap_or_default())
}

fn is_zero_usize(v: &usize) -> bool {
    *v == 0
}

`)

	writeRustStruct := func(derives, name string, fields []wireField) {
		fmt.Fprintf(&b, "#[derive(%s)]\npub struct %s {\n", derives, name)
		for _, f := range fields {
			if f.RustOption {
				b.WriteString("    #[serde(default)]\n")
			} else {
				b.WriteString("    #[serde(default, deserialize_with = \"deserialize_null_default\")]\n")
			}
			fmt.Fprintf(&b, "    pub %s: %s,\n", f.JSON, f.RustType)
		}
		b.WriteString("}\n\n")
	}

	writeRustStruct("Debug, Clone, Default, Deserialize, PartialEq, Eq", "HelloPayload", s.HelloPayload)
	writeRustStruct("Debug, Clone, Copy, Default, Deserialize, PartialEq, Eq", "SegmentWindow", s.SegmentWindow)
	writeRustStruct("Debug, Clone, Default, Deserialize, PartialEq, Eq", "JobStartPayload", s.JobStartPayload)

	b.WriteString(`/// Host -> Helper tagged JSON control envelope.
/// Deserializes via a flat ` + "`IncomingEnvelope`" + ` (avoiding serde's internal
/// ` + "`#[serde(tag = \"op\")]`" + ` ` + "`Content`" + ` buffering) so ` + "`spec`" + ` stays a zero-DOM
/// ` + "`Box<RawValue>`" + ` decoded directly from the wire slice in one pass.
#[derive(Debug)]
pub enum IncomingMessage {
    Hello(HelloPayload),
    Run {
        id: u64,
        kind: String,
        job_id: Option<String>,
        stream_key: Option<String>,
        fds: Vec<String>,
        slab_in_offset: usize,
        slab_in_len: usize,
        slab_out_offset: usize,
        slab_out_cap: usize,
        spec: Option<Box<RawValue>>,
    },
    Seek {
        id: u64,
        fds: Vec<String>,
        spec: Option<Box<RawValue>>,
    },
    Cancel {
        id: u64,
    },
    Ping,
    Shutdown,
}

impl<'de> Deserialize<'de> for IncomingMessage {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: Deserializer<'de>,
    {
        #[derive(Deserialize)]
        struct IncomingEnvelope {
            op: String,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            id: u64,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            kind: String,
            #[serde(default)]
            job_id: Option<String>,
            #[serde(default)]
            stream_key: Option<String>,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            fds: Vec<String>,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            slab_in_offset: usize,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            slab_in_len: usize,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            slab_out_offset: usize,
            #[serde(default, deserialize_with = "deserialize_null_default")]
            slab_out_cap: usize,
            #[serde(default)]
            spec: Option<Box<RawValue>>,
`)
	for _, f := range s.HelloPayload {
		if f.JSON == "fds" {
			continue
		}
		b.WriteString("            #[serde(default, deserialize_with = \"deserialize_null_default\")]\n")
		fmt.Fprintf(&b, "            %s: %s,\n", f.JSON, f.RustType)
	}
	b.WriteString(`        }

        let env = IncomingEnvelope::deserialize(deserializer)?;
        match env.op.as_str() {
            OP_HELLO => Ok(IncomingMessage::Hello(HelloPayload {
`)
	for _, f := range s.HelloPayload {
		fmt.Fprintf(&b, "                %s: env.%s,\n", f.JSON, f.JSON)
	}
	b.WriteString(`            })),
            OP_RUN => Ok(IncomingMessage::Run {
                id: env.id,
                kind: env.kind,
                job_id: env.job_id,
                stream_key: env.stream_key,
                fds: env.fds,
                slab_in_offset: env.slab_in_offset,
                slab_in_len: env.slab_in_len,
                slab_out_offset: env.slab_out_offset,
                slab_out_cap: env.slab_out_cap,
                spec: env.spec,
            }),
            OP_SEEK => Ok(IncomingMessage::Seek {
                id: env.id,
                fds: env.fds,
                spec: env.spec,
            }),
            OP_CANCEL => Ok(IncomingMessage::Cancel { id: env.id }),
            OP_PING => Ok(IncomingMessage::Ping),
            OP_SHUTDOWN => Ok(IncomingMessage::Shutdown),
            other => Err(serde::de::Error::unknown_variant(
                other,
                &[OP_HELLO, OP_RUN, OP_SEEK, OP_CANCEL, OP_PING, OP_SHUTDOWN],
            )),
        }
    }
}

/// Helper -> Host tagged JSON control envelope.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(tag = "op", rename_all = "snake_case")]
pub enum OutgoingMessage {
    Ready {
`)
	for _, f := range s.ReadyPayload {
		if f.JSON == "op" || f.RustType == "" {
			continue
		}
		if f.RustSkipZero {
			b.WriteString("        #[serde(default, skip_serializing_if = \"is_zero_usize\")]\n")
		}
		fmt.Fprintf(&b, "        %s: %s,\n", f.JSON, f.RustType)
	}
	b.WriteString(`    },
    Done {
        id: u64,
        job_id: String,
        canceled: bool,
        encode_ms: i64,
        frames: i64,
        #[serde(default, skip_serializing_if = "is_zero_usize")]
        slab_out_offset: usize,
        #[serde(default, skip_serializing_if = "is_zero_usize")]
        slab_out_len: usize,
        #[serde(skip_serializing_if = "Option::is_none")]
        result: Option<serde_json::Value>,
    },
    Err {
        id: u64,
        job_id: String,
        code: String,
        message: String,
        fallback_ok: bool,
    },
    Pong,
}
`)
	return []byte(b.String())
}

func emitGoJobSpecs(s wireSchema) ([]byte, error) {
	var b strings.Builder
	b.WriteString("// Code generated by scripts/gen-helperwire.go from internal/kernel/helperwire/schema.json. DO NOT EDIT.\n\n")
	b.WriteString("package helperwire\n\n")

	allStructs := make([]wireStruct, 0, len(s.JobSpecs)+len(s.JobResults))
	allStructs = append(allStructs, s.JobSpecs...)
	allStructs = append(allStructs, s.JobResults...)

	needsCMAF := false
	needsProbe := false
	for _, st := range allStructs {
		for _, f := range st.Fields {
			if strings.Contains(f.GoType, "cmaf.") {
				needsCMAF = true
			}
			if strings.Contains(f.GoType, "probe.") {
				needsProbe = true
			}
		}
	}
	if needsCMAF || needsProbe {
		b.WriteString("import (\n")
		if needsCMAF {
			b.WriteString("\t\"github.com/moooyo/goby/internal/kernel/cmaf\"\n")
		}
		if needsProbe {
			b.WriteString("\t\"github.com/moooyo/goby/internal/kernel/probe\"\n")
		}
		b.WriteString(")\n\n")
	}

	for _, st := range allStructs {
		if st.Doc != "" {
			fmt.Fprintf(&b, "// %s %s\n", st.GoName, st.Doc)
		}
		fmt.Fprintf(&b, "type %s struct {\n", st.GoName)
		for _, f := range st.Fields {
			tag := f.JSON
			if f.OmitEmpty {
				tag += ",omitempty"
			}
			fmt.Fprintf(&b, "\t%s %s `json:%q`\n", f.Go, f.GoType, tag)
		}
		b.WriteString("}\n\n")
	}

	formatted, err := format.Source([]byte(b.String()))
	if err != nil {
		return nil, fmt.Errorf("gofmt: %w\n%s", err, b.String())
	}
	return formatted, nil
}

func emitRustJobSpecs(s wireSchema) []byte {
	var b strings.Builder
	b.WriteString("// Code generated by scripts/gen-helperwire.go from internal/kernel/helperwire/schema.json. DO NOT EDIT.\n\n")

	needsDeserializer := false
	needsZeroI32 := false
	needsFalse := false
	for _, st := range s.JobSpecs {
		for _, f := range st.Fields {
			if f.RustDefault != "" && !f.RustOption {
				needsDeserializer = true
			}
		}
	}
	for _, st := range s.JobResults {
		for _, f := range st.Fields {
			switch f.RustSkipIf {
			case "zero_i32":
				needsZeroI32 = true
			case "false":
				needsFalse = true
			}
		}
	}

	if needsDeserializer {
		b.WriteString("use serde::{Deserialize, Deserializer, Serialize};\n\n")
	} else {
		b.WriteString("use serde::{Deserialize, Serialize};\n\n")
	}
	b.WriteString("use crate::wire_types_gen::deserialize_null_default;\n\n")

	if needsZeroI32 {
		b.WriteString("fn is_zero_i32(v: &i32) -> bool {\n    *v == 0\n}\n\n")
	}
	if needsFalse {
		b.WriteString("fn is_false(v: &bool) -> bool {\n    !*v\n}\n\n")
	}

	// Emit job spec structs (host -> helper requests).
	for _, st := range s.JobSpecs {
		hasCustomDefault := false
		for _, f := range st.Fields {
			if f.RustDefault != "" {
				hasCustomDefault = true
				break
			}
		}
		snakeStruct := camelToSnake(st.RustName)

		if hasCustomDefault {
			for _, f := range st.Fields {
				if f.RustDefault == "" || f.RustOption {
					continue
				}
				defFn := "default_" + snakeStruct + "_" + f.JSON
				deserFn := "deserialize_null_" + snakeStruct + "_" + f.JSON
				fmt.Fprintf(&b, "fn %s() -> %s {\n    %s\n}\n\n", defFn, f.RustType, f.RustDefault)
				fmt.Fprintf(&b, "fn %s<'de, D>(deserializer: D) -> Result<%s, D::Error>\nwhere\n    D: Deserializer<'de>,\n{\n    Ok(Option::<%s>::deserialize(deserializer)?.unwrap_or_else(%s))\n}\n\n",
					deserFn, f.RustType, f.RustType, defFn)
			}
		}

		if st.Doc != "" {
			fmt.Fprintf(&b, "/// %s %s\n", st.RustName, st.Doc)
		}
		derives := "Debug, Clone"
		if !hasCustomDefault {
			derives += ", Default"
		}
		derives += ", Deserialize, PartialEq"
		if !st.RustNoEq {
			derives += ", Eq"
		}
		fmt.Fprintf(&b, "#[derive(%s)]\n#[serde(default)]\npub struct %s {\n", derives, st.RustName)
		for _, f := range st.Fields {
			if f.RustOption {
				// Struct-level #[serde(default)] supplies Default::default() on missing keys
				// while Option::deserialize handles null and explicit values.
			} else if f.RustDefault != "" {
				defFn := "default_" + snakeStruct + "_" + f.JSON
				deserFn := "deserialize_null_" + snakeStruct + "_" + f.JSON
				fmt.Fprintf(&b, "    #[serde(default = %q, deserialize_with = %q)]\n", defFn, deserFn)
			} else {
				b.WriteString("    #[serde(default, deserialize_with = \"deserialize_null_default\")]\n")
			}
			fmt.Fprintf(&b, "    pub %s: %s,\n", f.JSON, f.RustType)
		}
		b.WriteString("}\n\n")

		if hasCustomDefault {
			fmt.Fprintf(&b, "impl Default for %s {\n    fn default() -> Self {\n        Self {\n", st.RustName)
			for _, f := range st.Fields {
				if f.RustDefault != "" {
					if f.RustOption {
						fmt.Fprintf(&b, "            %s: %s,\n", f.JSON, f.RustDefault)
					} else {
						defFn := "default_" + snakeStruct + "_" + f.JSON
						fmt.Fprintf(&b, "            %s: %s(),\n", f.JSON, defFn)
					}
				} else {
					fmt.Fprintf(&b, "            %s: Default::default(),\n", f.JSON)
				}
			}
			b.WriteString("        }\n    }\n}\n\n")
		}
	}

	// Emit job result structs (helper -> host structured outputs).
	for _, st := range s.JobResults {
		if st.Doc != "" {
			fmt.Fprintf(&b, "/// %s %s\n", st.RustName, st.Doc)
		}
		derives := "Debug, Clone, Default, Serialize, Deserialize, PartialEq"
		if !st.RustNoEq {
			derives += ", Eq"
		}
		fmt.Fprintf(&b, "#[derive(%s)]\n#[serde(default)]\npub struct %s {\n", derives, st.RustName)
		for _, f := range st.Fields {
			switch f.RustSkipIf {
			case "option_none":
				b.WriteString("    #[serde(skip_serializing_if = \"Option::is_none\")]\n")
			case "string_empty":
				b.WriteString("    #[serde(skip_serializing_if = \"String::is_empty\")]\n")
			case "zero_i32":
				b.WriteString("    #[serde(skip_serializing_if = \"is_zero_i32\")]\n")
			case "false":
				b.WriteString("    #[serde(skip_serializing_if = \"is_false\")]\n")
			}
			fmt.Fprintf(&b, "    pub %s: %s,\n", f.JSON, f.RustType)
		}
		b.WriteString("}\n\n")
	}

	return []byte(b.String())
}

func camelToSnake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteByte(byte(r - 'A' + 'a'))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func firstLineDiff(actual, expected []byte) string {
	aLines := strings.Split(string(actual), "\n")
	eLines := strings.Split(string(expected), "\n")
	maxLines := max(len(aLines), len(eLines))
	for i := 0; i < maxLines; i++ {
		var a, e string
		if i < len(aLines) {
			a = aLines[i]
		}
		if i < len(eLines) {
			e = eLines[i]
		}
		if a != e {
			return "first diff at line " + strconv.Itoa(i+1) + ": got " + strconv.Quote(a) + ", want " + strconv.Quote(e)
		}
	}
	return "byte length mismatch"
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("could not locate repository root containing go.mod")
		}
		dir = parent
	}
}
