package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/semay-cli/minig-v0/internal/safety"
)

type generateUITool struct {
	ws *safety.Workspace
}

func (t *generateUITool) Name() string   { return "generate_ui" }
func (t *generateUITool) ReadOnly() bool { return false }
func (t *generateUITool) Description() string {
	return "Scaffold a frontend from an OpenAPI document only when the user explicitly asked to build or generate a UI. Do not call it for explanations, edits, or questions. Writes complete files from the spec and does not truncate it."
}
func (t *generateUITool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["spec_path"],
		"properties": {
			"spec_path": {"type": "string", "description": "Workspace path to the OpenAPI JSON file, usually spec/doc.json"},
			"profile": {"type": "string", "description": "base or enterprise. enterprise adds routing, forms, axios, and auth when the spec defines them."},
			"api_base_url": {"type": "string", "description": "Origin plus any path prefix the API is served under, e.g. http://localhost:7500/api/v1. Defaults to the spec host and basePath."}
		}
	}`)
}

func (t *generateUITool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		SpecPath   string `json:"spec_path"`
		Profile    string `json:"profile"`
		APIBaseURL string `json:"api_base_url"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse generate_ui arguments: %w", err)
	}
	profile := strings.TrimSpace(args.Profile)
	if profile == "" {
		profile = "base"
	}
	specPath := strings.TrimSpace(args.SpecPath)
	if specPath == "" {
		specPath = "spec/doc.json"
	}
	abs, err := t.ws.ResolveExisting(specPath)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return "", err
	}
	tags, doc, err := parseUISpec(raw, profile == "enterprise")
	if err != nil {
		return "", err
	}
	catalog, err := json.MarshalIndent(tags, "", "  ")
	if err != nil {
		return "", err
	}
	files := map[string]string{
		"package.json":                 packageJSON,
		"tsconfig.json":                tsconfigJSON,
		"vite.config.ts":               viteConfigTS,
		"index.html":                   indexHTML,
		"components.json":              componentsJSON,
		"src/index.css":                indexCSS,
		"src/vite-env.d.ts":            viteEnvDTS,
		"src/main.tsx":                 mainTSX,
		"src/lib/utils.ts":             utilsTS,
		"src/api/catalog.ts":           catalogTSHeader + string(catalog) + "\n",
		"src/api/client.ts":            clientTS,
		"src/components/ui/button.tsx": buttonTSX,
		"src/components/ui/card.tsx":   cardTSX,
		"src/components/ui/input.tsx":  inputTSX,
		"src/App.tsx":                  appTSX,
	}
	wrote := "base"
	if profile == "enterprise" {
		extra := enterpriseOverlay(string(catalog), tags, doc)
		if len(extra) == 0 {
			return "", errors.New("enterprise UI profile is not available")
		}
		for rel, content := range extra {
			files[rel] = content
		}
		wrote = "enterprise"
	}
	base := strings.TrimRight(strings.TrimSpace(args.APIBaseURL), "/")
	if base == "" {
		base = specBaseURL(doc)
	}
	if base != "" && base != defaultAPIBase {
		for rel, content := range files {
			files[rel] = strings.ReplaceAll(content, defaultAPIBase, base)
		}
	}
	if err := t.writeFile(filepath.Join(".minig", "ui-profile"), wrote+"\n"); err != nil {
		return "", err
	}
	var written []string
	for rel, content := range files {
		if err := t.writeFile(rel, content); err != nil {
			return "", err
		}
		written = append(written, rel)
	}
	sort.Strings(written)
	ops := 0
	for _, tag := range tags {
		ops += len(tag.Operations)
	}
	return fmt.Sprintf("generated %d files, %d tags, %d operations\n%s", len(written), len(tags), ops, strings.Join(written, "\n")), nil
}

func (t *generateUITool) writeFile(rel, content string) error {
	abs, err := t.ws.Resolve(rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	return os.WriteFile(abs, []byte(content), 0o644)
}

type uiParam struct {
	Name     string   `json:"name"`
	In       string   `json:"in"`
	Required bool     `json:"required"`
	Type     string   `json:"type,omitempty"`
	Format   string   `json:"format,omitempty"`
	Enum     []string `json:"enum,omitempty"`
}

type uiOp struct {
	Method  string    `json:"method"`
	Path    string    `json:"path"`
	Summary string    `json:"summary"`
	Params  []uiParam `json:"params"`
	Stream  bool      `json:"stream,omitempty"`
}

type uiTag struct {
	Name       string `json:"name"`
	Operations []uiOp `json:"operations"`
}

func parseUISpec(raw []byte, expand bool) ([]uiTag, map[string]any, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil, fmt.Errorf("spec is not JSON: %w", err)
	}
	paths, _ := doc["paths"].(map[string]any)
	if len(paths) == 0 {
		return nil, nil, errors.New("spec has no paths")
	}
	grouped := map[string][]uiOp{}
	pathNames := make([]string, 0, len(paths))
	for path := range paths {
		pathNames = append(pathNames, path)
	}
	sort.Strings(pathNames)
	for _, path := range pathNames {
		methods, _ := paths[path].(map[string]any)
		for _, method := range []string{"get", "post", "put", "patch", "delete"} {
			op, _ := methods[method].(map[string]any)
			if op == nil {
				continue
			}
			tag := "Other"
			if tags, _ := op["tags"].([]any); len(tags) > 0 {
				if name, _ := tags[0].(string); strings.TrimSpace(name) != "" {
					tag = strings.TrimSpace(name)
				}
			}
			summary, _ := op["summary"].(string)
			if summary == "" {
				summary, _ = op["operationId"].(string)
			}
			grouped[tag] = append(grouped[tag], uiOp{
				Method:  strings.ToUpper(method),
				Path:    path,
				Summary: strings.Join(strings.Fields(summary), " "),
				Params:  uiParams(op["parameters"], doc, expand),
				Stream:  strings.Contains(strings.ToLower(path), "/stream"),
			})
		}
	}
	names := make([]string, 0, len(grouped))
	for name := range grouped {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]uiTag, 0, len(names))
	for _, name := range names {
		ops := grouped[name]
		if ops == nil {
			ops = []uiOp{}
		}
		out = append(out, uiTag{Name: name, Operations: ops})
	}
	if len(out) == 0 {
		return nil, nil, errors.New("spec has no operations")
	}
	return out, doc, nil
}

func uiParams(raw any, doc map[string]any, expand bool) []uiParam {
	items, _ := raw.([]any)
	out := []uiParam{}
	for _, item := range items {
		param, _ := item.(map[string]any)
		if param == nil {
			continue
		}
		name, _ := param["name"].(string)
		where, _ := param["in"].(string)
		if name == "" || (where != "path" && where != "query" && where != "body") {
			continue
		}
		required, _ := param["required"].(bool)
		if where == "body" && expand {
			if fields := expandBody(param, doc); len(fields) > 0 {
				out = append(out, fields...)
				continue
			}
		}
		typ, format, enumValues := paramMeta(param, doc)
		out = append(out, uiParam{
			Name:     name,
			In:       where,
			Required: required || where == "path",
			Type:     typ,
			Format:   format,
			Enum:     enumValues,
		})
	}
	return out
}

func expandBody(param map[string]any, doc map[string]any) []uiParam {
	schema, _ := param["schema"].(map[string]any)
	schema = derefSchema(schema, doc)
	props, _ := schema["properties"].(map[string]any)
	if len(props) == 0 {
		return nil
	}
	required := map[string]bool{}
	if list, ok := schema["required"].([]any); ok {
		for _, item := range list {
			if name, ok := item.(string); ok {
				required[name] = true
			}
		}
	}
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]uiParam, 0, len(names))
	for _, name := range names {
		prop, _ := props[name].(map[string]any)
		prop = derefSchema(prop, doc)
		typ, _ := prop["type"].(string)
		format, _ := prop["format"].(string)
		out = append(out, uiParam{
			Name:     name,
			In:       "body",
			Required: required[name],
			Type:     typ,
			Format:   format,
			Enum:     enumStrings(prop["enum"]),
		})
	}
	return out
}

func paramMeta(param map[string]any, doc map[string]any) (string, string, []string) {
	if typ, _ := param["type"].(string); typ != "" {
		format, _ := param["format"].(string)
		return typ, format, enumStrings(param["enum"])
	}
	schema, _ := param["schema"].(map[string]any)
	schema = derefSchema(schema, doc)
	if schema == nil {
		return "", "", nil
	}
	typ, _ := schema["type"].(string)
	format, _ := schema["format"].(string)
	return typ, format, enumStrings(schema["enum"])
}

func derefSchema(schema map[string]any, doc map[string]any) map[string]any {
	if schema == nil {
		return nil
	}
	ref, _ := schema["$ref"].(string)
	if ref == "" || doc == nil {
		return schema
	}
	name := ref
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		name = ref[i+1:]
	}
	defs, _ := doc["definitions"].(map[string]any)
	if defs == nil {
		comps, _ := doc["components"].(map[string]any)
		defs, _ = comps["schemas"].(map[string]any)
	}
	next, _ := defs[name].(map[string]any)
	if next == nil {
		return schema
	}
	return next
}

func enumStrings(raw any) []string {
	items, _ := raw.([]any)
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok && text != "" {
			out = append(out, text)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

const packageJSON = `{
  "name": "pg-v0",
  "private": true,
  "version": "0.0.0",
  "type": "module",
  "scripts": {
    "dev": "vite",
    "build": "tsc --noEmit && vite build",
    "preview": "vite preview"
  },
  "dependencies": {
    "@radix-ui/react-slot": "^1.1.2",
    "@tanstack/react-query": "^5.62.8",
    "class-variance-authority": "^0.7.1",
    "clsx": "^2.1.1",
    "lucide-react": "^0.469.0",
    "react": "^18.3.1",
    "react-dom": "^18.3.1",
    "tailwind-merge": "^2.6.0"
  },
  "devDependencies": {
    "@tailwindcss/vite": "^4.0.0",
    "@types/react": "^18.3.18",
    "@types/react-dom": "^18.3.5",
    "@vitejs/plugin-react": "^4.3.4",
    "tailwindcss": "^4.0.0",
    "typescript": "^5.7.2",
    "vite": "^6.0.6"
  }
}
`

const tsconfigJSON = `{
  "compilerOptions": {
    "target": "ES2022",
    "useDefineForClassFields": true,
    "lib": ["ES2022", "DOM", "DOM.Iterable"],
    "module": "ESNext",
    "skipLibCheck": true,
    "moduleResolution": "bundler",
    "isolatedModules": true,
    "moduleDetection": "force",
    "noEmit": true,
    "jsx": "react-jsx",
    "strict": true,
    "noUnusedLocals": true,
    "noUnusedParameters": true,
    "noFallthroughCasesInSwitch": true
  },
  "include": ["src"]
}
`

const viteConfigTS = `import { defineConfig } from "vite"
import react from "@vitejs/plugin-react"
import tailwindcss from "@tailwindcss/vite"

export default defineConfig({
  plugins: [react(), tailwindcss()],
  preview: { host: "127.0.0.1", port: 4173 },
})
`

const indexHTML = `<!doctype html>
<html lang="en">
  <head>
    <meta charset="UTF-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1.0" />
    <title>Services</title>
  </head>
  <body>
    <div id="root"></div>
    <script type="module" src="/src/main.tsx"></script>
  </body>
</html>
`

const componentsJSON = `{
  "$schema": "https://ui.shadcn.com/schema.json",
  "style": "new-york",
  "rsc": false,
  "tsx": true,
  "tailwind": { "css": "src/index.css", "baseColor": "slate" },
  "aliases": { "components": "@/components", "utils": "@/lib/utils", "ui": "@/components/ui" }
}
`

const indexCSS = `@import "tailwindcss";
`

const viteEnvDTS = `/// <reference types="vite/client" />
`

const mainTSX = `import { StrictMode } from "react"
import { createRoot } from "react-dom/client"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { App } from "./App"
import "./index.css"

const queryClient = new QueryClient()
const root = document.getElementById("root")
if (!root) {
  throw new Error("root element missing")
}

createRoot(root).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <App />
    </QueryClientProvider>
  </StrictMode>,
)
`

const utilsTS = `import { clsx, type ClassValue } from "clsx"
import { twMerge } from "tailwind-merge"

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs))
}
`

const catalogTSHeader = `export type Param = { name: string; in: "path" | "query" | "body"; required: boolean; type?: string; format?: string; enum?: string[] }
export type Operation = { method: string; path: string; summary: string; params: Param[]; stream?: boolean }
export type ServiceTag = { name: string; operations: Operation[] }
export const services: ServiceTag[] = `

const clientTS = `import type { Operation } from "./catalog"

const API_BASE = "http://localhost:7500"

export async function callOperation(op: Operation, values: Record<string, string>, token: string): Promise<string> {
  let path = op.path
  const query = new URLSearchParams()
  for (const param of op.params) {
    const value = values[param.name] ?? ""
    if (param.in === "path") {
      path = path.split("{" + param.name + "}").join(encodeURIComponent(value))
    } else if (param.in === "query" && value !== "") {
      query.set(param.name, value)
    }
  }
  const qs = query.toString()
  const url = API_BASE + path + (qs ? "?" + qs : "")
  const headers: Record<string, string> = { Accept: "application/json" }
  if (token.trim() !== "") {
    headers.Authorization = token.indexOf("Bearer ") === 0 ? token : "Bearer " + token
  }
  let body: string | undefined
  const bodyParam = op.params.find((param) => param.in === "body")
  if (bodyParam && op.method !== "GET" && op.method !== "DELETE") {
    const raw = values[bodyParam.name] ?? "{}"
    body = raw.trim() === "" ? "{}" : raw
    headers["Content-Type"] = "application/json"
  }
  const response = await fetch(url, { method: op.method, headers, body })
  const text = await response.text()
  if (!response.ok) {
    throw new Error(String(response.status) + " " + text)
  }
  return text
}
`

const buttonTSX = `import { Slot } from "@radix-ui/react-slot"
import { cva, type VariantProps } from "class-variance-authority"
import type { ButtonHTMLAttributes } from "react"
import { cn } from "../../lib/utils"

const buttonVariants = cva(
  "inline-flex items-center justify-center rounded-md text-sm font-medium transition-colors disabled:pointer-events-none disabled:opacity-50",
  {
    variants: {
      variant: {
        default: "bg-slate-900 text-white hover:bg-slate-800",
        outline: "border border-slate-200 bg-white hover:bg-slate-100",
        ghost: "hover:bg-slate-100",
      },
      size: {
        default: "h-9 px-4 py-2",
        icon: "h-9 w-9",
      },
    },
    defaultVariants: { variant: "default", size: "default" },
  },
)

type ButtonProps = ButtonHTMLAttributes<HTMLButtonElement> &
  VariantProps<typeof buttonVariants> & { asChild?: boolean }

export function Button({ className, variant, size, asChild = false, ...props }: ButtonProps) {
  const classes = cn(buttonVariants({ variant, size }), className)
  if (asChild) {
    return <Slot className={classes} {...props} />
  }
  return <button className={classes} {...props} />
}
`

const cardTSX = `import type { HTMLAttributes } from "react"
import { cn } from "../../lib/utils"

export function Card({ className, ...props }: HTMLAttributes<HTMLDivElement>) {
  return <div className={cn("rounded-xl border border-slate-200 bg-white shadow-sm", className)} {...props} />
}

export function CardHeader({ className, ...props }: HTMLAttributes<HTMLDivElement>) {
  return <div className={cn("flex flex-col gap-1 p-4 sm:p-6", className)} {...props} />
}

export function CardTitle({ className, ...props }: HTMLAttributes<HTMLHeadingElement>) {
  return <h2 className={cn("text-lg font-semibold sm:text-xl", className)} {...props} />
}

export function CardContent({ className, ...props }: HTMLAttributes<HTMLDivElement>) {
  return <div className={cn("p-4 pt-0 sm:p-6 sm:pt-0", className)} {...props} />
}
`

const inputTSX = `import type { InputHTMLAttributes } from "react"
import { cn } from "../../lib/utils"

export function Input({ className, ...props }: InputHTMLAttributes<HTMLInputElement>) {
  return (
    <input
      className={cn("flex h-9 w-full rounded-md border border-slate-200 bg-white px-3 py-1 text-sm", className)}
      {...props}
    />
  )
}
`

const appTSX = `import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Menu } from "lucide-react"
import { services, type Operation } from "./api/catalog"
import { callOperation } from "./api/client"
import { Button } from "./components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "./components/ui/card"
import { Input } from "./components/ui/input"

function missingRequired(op: Operation, values: Record<string, string>) {
  return op.params.filter((param) => param.required && (values[param.name] ?? "").trim() === "")
}

export function App() {
  const [tag, setTag] = useState(services[0]?.name ?? "")
  const [open, setOpen] = useState(false)
  const [token, setToken] = useState("")
  const current = services.find((item) => item.name === tag) ?? services[0]

  return (
    <div className="min-h-screen bg-slate-50 text-slate-900">
      <header className="flex items-center gap-3 border-b border-slate-200 bg-white px-4 py-3 md:hidden">
        <Button variant="outline" size="icon" onClick={() => setOpen(true)} aria-label="Open menu">
          <Menu className="h-4 w-4" />
        </Button>
        <span className="font-semibold">Services</span>
      </header>
      {open ? (
        <button className="fixed inset-0 z-30 bg-black/40 md:hidden" aria-label="Close menu" onClick={() => setOpen(false)} />
      ) : null}
      <div className="md:grid md:grid-cols-[16rem_1fr] xl:grid-cols-[18rem_1fr]">
        <aside className={(open ? "fixed inset-y-0 left-0 z-40 flex w-64 " : "hidden ") + "flex-col border-r border-slate-200 bg-white md:sticky md:top-0 md:flex md:h-screen"}>
          <div className="px-4 py-4 text-lg font-semibold">Services</div>
          <nav className="flex-1 space-y-1 overflow-auto px-2 pb-4">
            {services.map((item) => (
              <Button
                key={item.name}
                variant={item.name === current?.name ? "default" : "ghost"}
                className="w-full justify-start"
                onClick={() => {
                  setTag(item.name)
                  setOpen(false)
                }}
              >
                {item.name}
              </Button>
            ))}
          </nav>
        </aside>
        <main className="p-4 sm:p-6 md:p-8 lg:p-10 xl:p-12">
          <div className="mb-4 max-w-xl">
            <label className="mb-1 block text-sm font-medium" htmlFor="token">API token</label>
            <Input id="token" value={token} placeholder="Optional bearer token" onChange={(event) => setToken(event.target.value)} />
          </div>
          {current ? <ServicePanel tagName={current.name} operations={current.operations} token={token} /> : <p>No services in the spec.</p>}
        </main>
      </div>
    </div>
  )
}

function ServicePanel({ tagName, operations, token }: { tagName: string; operations: Operation[]; token: string }) {
  const [opIndex, setOpIndex] = useState(0)
  const [values, setValues] = useState<Record<string, string>>({})
  const op = operations[opIndex] ?? operations[0]
  const client = useQueryClient()
  const ready = op ? missingRequired(op, values).length === 0 : false
  const query = useQuery({
    queryKey: [tagName, op?.method, op?.path, values, token],
    enabled: Boolean(op && op.method === "GET" && ready),
    queryFn: () => callOperation(op as Operation, values, token),
  })
  const mutation = useMutation({
    mutationFn: () => callOperation(op as Operation, values, token),
    onSuccess: () => client.invalidateQueries({ queryKey: [tagName] }),
  })
  if (!op) {
    return <p>This service has no operations.</p>
  }
  const result = op.method === "GET" ? query.data : mutation.data
  const error = op.method === "GET" ? query.error : mutation.error
  return (
    <Card>
      <CardHeader>
        <CardTitle>{tagName}</CardTitle>
        <p className="text-sm text-slate-600">{op.summary || op.method + " " + op.path}</p>
      </CardHeader>
      <CardContent className="space-y-4">
        <label className="block text-sm font-medium" htmlFor="operation">Operation</label>
        <select
          id="operation"
          className="w-full rounded-md border border-slate-200 bg-white p-2 text-sm sm:max-w-xl lg:max-w-3xl"
          value={String(opIndex)}
          onChange={(event) => {
            setOpIndex(Number(event.target.value))
            setValues({})
          }}
        >
          {operations.map((item, index) => (
            <option key={item.method + item.path} value={index}>
              {item.method} {item.path}
            </option>
          ))}
        </select>
        <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
          {op.params.filter((param) => param.in !== "body").map((param) => (
            <label key={param.name} className="block text-sm">
              <span className="mb-1 block font-medium">
                {param.name}{param.required ? " *" : ""} <span className="font-normal text-slate-500">({param.in})</span>
              </span>
              <Input
                value={values[param.name] ?? ""}
                onChange={(event) => setValues({ ...values, [param.name]: event.target.value })}
              />
            </label>
          ))}
        </div>
        {op.params.filter((param) => param.in === "body").map((param) => (
          <label key={param.name} className="block text-sm">
            <span className="mb-1 block font-medium">{param.name} body</span>
            <textarea
              className="min-h-28 w-full rounded-md border border-slate-200 p-2 font-mono text-xs sm:text-sm"
              value={values[param.name] ?? ""}
              placeholder="{}"
              onChange={(event) => setValues({ ...values, [param.name]: event.target.value })}
            />
          </label>
        ))}
        {op.method === "GET" ? (
          <p className="text-sm text-slate-600">{query.isFetching ? "Loading..." : ready ? "Live query" : "Fill required fields to load."}</p>
        ) : (
          <Button disabled={!ready || mutation.isPending} onClick={() => mutation.mutate()}>
            {mutation.isPending ? "Sending..." : op.method + " " + op.path}
          </Button>
        )}
        {error ? <pre className="overflow-auto rounded-md bg-red-50 p-3 text-xs text-red-700 sm:text-sm">{String(error)}</pre> : null}
        {result ? <pre className="overflow-auto rounded-md bg-slate-900 p-3 text-xs text-slate-50 sm:text-sm lg:text-base">{result}</pre> : null}
      </CardContent>
    </Card>
  )
}
`

// defaultAPIBase is the origin baked into the templates; generate_ui replaces
// it with the real API base.
const defaultAPIBase = "http://localhost:7500"

// specBaseURL builds scheme://host/basePath when the spec declares a host.
func specBaseURL(doc map[string]any) string {
	host, _ := doc["host"].(string)
	if strings.TrimSpace(host) == "" {
		return ""
	}
	scheme := "http"
	if schemes, _ := doc["schemes"].([]any); len(schemes) > 0 {
		if first, _ := schemes[0].(string); first != "" {
			scheme = first
		}
	}
	basePath, _ := doc["basePath"].(string)
	return strings.TrimRight(scheme+"://"+host+"/"+strings.Trim(basePath, "/"), "/")
}
