package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	fiber "github.com/gofiber/fiber/v3"
	"gopkg.in/yaml.v3"
)

// TestOpenAPISpecMatchesRoutes is the drift detector. It registers
// every client-API route the production binary exposes onto a
// throwaway fiber app, then walks the embedded OpenAPI spec — and
// asserts the two sets of (method, path) tuples are equal. Any
// route added in main.go without a matching path in openapi.yaml
// (or vice-versa) trips this test, so the contract published at
// `GET /v1/openapi.yaml` cannot silently fall out of sync with
// what the binary actually serves.
//
// Approach notes:
//   - We drive `registerClientRoutes` directly rather than spinning
//     up the management/dist HTTP listeners — the spec only covers
//     the client API. Auth token is empty so handler wiring is
//     identical to production but no Authorization header is
//     required (the routes themselves are registered identically).
//   - Fiber stores params as `:key`; OpenAPI uses `{key}`. We
//     normalize to OpenAPI form before comparing.
//   - We ignore fiber's auto-registered HEAD-for-GET and OPTIONS
//     handlers, only counting the methods we explicitly registered.
func TestOpenAPISpecMatchesRoutes(t *testing.T) {
	t.Parallel()

	codeRoutes := registeredCodeRoutes(t)
	specRoutes := documentedSpecRoutes(t)

	missingFromSpec := difference(codeRoutes, specRoutes)
	if len(missingFromSpec) > 0 {
		t.Errorf("routes registered in code but NOT documented in openapi.yaml:\n  %s", strings.Join(missingFromSpec, "\n  "))
	}

	missingFromCode := difference(specRoutes, codeRoutes)
	if len(missingFromCode) > 0 {
		t.Errorf("paths documented in openapi.yaml but NOT registered in code:\n  %s", strings.Join(missingFromCode, "\n  "))
	}
}

// registeredCodeRoutes returns every route of the client API, read from
// the same table the server registers its routes from. A route cannot
// exist without being in that table, so it cannot escape this check
// either.
func registeredCodeRoutes(t *testing.T) map[string]struct{} {
	t.Helper()

	out := map[string]struct{}{}

	for _, route := range clientRoutes() {
		out[normalize(route.method, route.path)] = struct{}{}
	}

	if len(out) == 0 {
		t.Fatal("the client route table is empty")
	}

	return out
}

// documentedSpecRoutes parses the embedded YAML and projects every
// (method, path) tuple it documents. Only the standard HTTP
// methods are considered — keys like `parameters`, `summary`, and
// `description` at the path-item level are skipped.
func documentedSpecRoutes(t *testing.T) map[string]struct{} {
	t.Helper()

	type pathItem map[string]yaml.Node

	var doc struct {
		Paths map[string]pathItem `yaml:"paths"`
	}

	err := yaml.Unmarshal(openapiSpec, &doc)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}

	httpMethods := map[string]string{
		"get":     fiber.MethodGet,
		"put":     fiber.MethodPut,
		"post":    fiber.MethodPost,
		"delete":  fiber.MethodDelete,
		"head":    fiber.MethodHead,
		"options": fiber.MethodOptions,
		"patch":   fiber.MethodPatch,
		"trace":   fiber.MethodTrace,
	}

	out := map[string]struct{}{}

	for path, item := range doc.Paths {
		for op := range item {
			method, ok := httpMethods[strings.ToLower(op)]
			if !ok {
				continue
			}

			out[normalize(method, path)] = struct{}{}
		}
	}

	return out
}

// normalize converts a fiber-style or OpenAPI-style path into the
// shared comparison form: METHOD followed by the OpenAPI
// `{param}` representation. Fiber's `:key` becomes `{key}`; query
// strings are not part of the path identity (OpenAPI tracks them
// as separate `parameters` entries).
func normalize(method, path string) string {
	out := make([]byte, 0, len(path))

	for i := 0; i < len(path); i++ {
		if path[i] != ':' {
			out = append(out, path[i])

			continue
		}

		j := i + 1

		for j < len(path) && path[j] != '/' {
			j++
		}

		out = append(out, '{')
		out = append(out, path[i+1:j]...)
		out = append(out, '}')
		i = j - 1
	}

	return method + " " + string(out)
}

// difference returns sorted entries present in a but not in b.
// Sorted output keeps the failure message stable across runs so
// CI failures are diff-friendly.
func difference(a, b map[string]struct{}) []string {
	var out []string

	for k := range a {
		if _, ok := b[k]; !ok {
			out = append(out, k)
		}
	}

	slices.Sort(out)

	return out
}

// declaredErrorCodes returns the value of every string constant of this
// package whose name starts with "code": the codes the server can put in
// an error envelope. They are read from the source so that a code added
// to the server cannot be left out of this check.
func declaredErrorCodes(t *testing.T) []string {
	t.Helper()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read the package directory: %v", err)
	}

	var codes []string

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		file, parseErr := parser.ParseFile(token.NewFileSet(), name, nil, parser.SkipObjectResolution)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", name, parseErr)
		}

		codes = append(codes, errorCodeConstants(file)...)
	}

	if len(codes) == 0 {
		t.Fatal("found no error code constants: the check would pass against anything")
	}

	slices.Sort(codes)

	return codes
}

// errorCodeConstants returns the string values of the constants in file
// whose name starts with "code".
func errorCodeConstants(file *ast.File) []string {
	var codes []string

	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}

		for _, spec := range gen.Specs {
			if value, isValue := spec.(*ast.ValueSpec); isValue {
				codes = append(codes, codesOf(value)...)
			}
		}
	}

	return codes
}

// codesOf returns the string values of the constants one declaration
// line names with a "code" prefix.
func codesOf(value *ast.ValueSpec) []string {
	var codes []string

	for i, name := range value.Names {
		if !strings.HasPrefix(name.Name, "code") || i >= len(value.Values) {
			continue
		}

		lit, isLit := value.Values[i].(*ast.BasicLit)
		if !isLit || lit.Kind != token.STRING {
			continue
		}

		code, err := strconv.Unquote(lit.Value)
		if err == nil {
			codes = append(codes, code)
		}
	}

	return codes
}

// The codes of the error envelope are part of the contract: a client
// switches on them. The description must list exactly the codes the
// server can send.
func TestOpenAPISpecListsEveryErrorCode(t *testing.T) {
	t.Parallel()

	var doc struct {
		Components struct {
			Schemas struct {
				ErrorResponse struct {
					Properties struct {
						Code struct {
							Enum []string `yaml:"enum"`
						} `yaml:"code"`
					} `yaml:"properties"`
				} `yaml:"ErrorResponse"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}

	err := yaml.Unmarshal(openapiSpec, &doc)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}

	documented := slices.Clone(doc.Components.Schemas.ErrorResponse.Properties.Code.Enum)
	slices.Sort(documented)

	if declared := declaredErrorCodes(t); !slices.Equal(declared, documented) {
		t.Fatalf("error codes of the server and of openapi.yaml differ:\n  server:      %v\n  description: %v", declared, documented)
	}
}

// A node below its minimum cluster size answers every route that reads
// or writes cache content with a 503. The description must say so for
// each of them, or a generated client treats the answer as undocumented.
func TestOpenAPISpecDocumentsThe503OfEveryDataRoute(t *testing.T) {
	t.Parallel()

	// A path item holds operations next to keys of other shapes, such as
	// a parameter list, so each operation is decoded on its own.
	var doc struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}

	err := yaml.Unmarshal(openapiSpec, &doc)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}

	checked := 0

	for _, route := range clientRoutes() {
		if !route.data {
			continue
		}

		checked++

		path := strings.TrimPrefix(normalize(route.method, route.path), route.method+" ")

		node, documented := doc.Paths[path][strings.ToLower(route.method)]
		if !documented {
			t.Errorf("%s %s is not in openapi.yaml", route.method, path)

			continue
		}

		var operation struct {
			Responses map[string]yaml.Node `yaml:"responses"`
		}

		decodeErr := node.Decode(&operation)
		if decodeErr != nil {
			t.Fatalf("decode %s %s: %v", route.method, path, decodeErr)
		}

		if _, has := operation.Responses["503"]; !has {
			t.Errorf("%s %s does not document its 503 answer", route.method, path)
		}
	}

	if checked == 0 {
		t.Fatal("the route table marks no route as a data route")
	}
}
