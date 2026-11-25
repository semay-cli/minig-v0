package builtin

import (
	"encoding/json"
	"fmt"
	"strings"
)

func enterpriseOverlay(catalog string, tags []uiTag, doc map[string]any) map[string]string {
	_ = catalog
	loginPath, loginFields := findLogin(tags)
	if loginFields == nil {
		loginFields = []uiParam{}
	}
	access := ""
	refresh := ""
	if schemaHas(doc, "access_token") {
		access = "access_token"
	}
	if schemaHas(doc, "refresh_token") {
		refresh = "refresh_token"
	}
	noteTag, notePath := findMatch(tags, "notification")
	analyticsTag, analyticsPath := findMatch(tags, "analytic")
	if analyticsPath == "" {
		analyticsTag, analyticsPath = findMatch(tags, "metric")
	}
	return map[string]string{
		"package.json":                             enterprisePackageJSON,
		"index.html":                               enterpriseIndexHTML,
		"src/index.css":                            enterpriseIndexCSS,
		"src/main.tsx":                             enterpriseMainTSX,
		"src/App.tsx":                              enterpriseAppTSX,
		"src/api/client.ts":                        enterpriseClientReexport,
		".env.example":                             "VITE_API_BASE_URL=http://localhost:7500\n",
		"README.md":                                enterpriseReadme(tags, loginPath, access, refresh, notePath, analyticsPath, mentionsSecurity(doc)),
		"src/config/env.ts":                        enterpriseEnvTS,
		"src/config/api-map.ts":                    renderAPIMap(loginPath, loginFields, access, refresh, loginPath != "", notePath, noteTag, analyticsPath, analyticsTag),
		"src/lib/api-client.ts":                    enterpriseAPIClient,
		"src/lib/query-client.ts":                  enterpriseQueryClient,
		"src/lib/permissions.ts":                   enterprisePermissions,
		"src/lib/records.ts":                       enterpriseRecords,
		"src/services/operations.ts":               enterpriseOperations,
		"src/app/providers.tsx":                    enterpriseProviders,
		"src/hooks/useServiceQuery.ts":             enterpriseServiceHook,
		"src/hooks/useResourceCounts.ts":           enterpriseCountsHook,
		"src/features/services/schema.ts":          enterpriseSchema,
		"src/components/ui/button.tsx":             enterpriseButton,
		"src/components/ui/card.tsx":               enterpriseCard,
		"src/components/ui/input.tsx":              enterpriseInput,
		"src/components/shared/kit.tsx":            enterpriseKit,
		"src/components/layout/AppShell.tsx":       enterpriseShell,
		"src/features/auth/LoginPage.tsx":          enterpriseLogin,
		"src/features/dashboard/DashboardPage.tsx": enterpriseDashboard,
		"src/features/services/ServicePage.tsx":    enterpriseServicePage,
	}
}

func findLogin(tags []uiTag) (string, []uiParam) {
	for _, tag := range tags {
		for _, op := range tag.Operations {
			if op.Method == "POST" && strings.HasSuffix(op.Path, "/login") {
				fields := []uiParam{}
				for _, param := range op.Params {
					if param.In == "body" {
						fields = append(fields, param)
					}
				}
				return op.Path, fields
			}
		}
	}
	return "", nil
}

func schemaHas(doc map[string]any, key string) bool {
	defs, _ := doc["definitions"].(map[string]any)
	if defs == nil {
		comps, _ := doc["components"].(map[string]any)
		defs, _ = comps["schemas"].(map[string]any)
	}
	for _, raw := range defs {
		obj, _ := raw.(map[string]any)
		props, _ := obj["properties"].(map[string]any)
		if _, ok := props[key]; ok {
			return true
		}
	}
	return false
}

func findMatch(tags []uiTag, part string) (string, string) {
	part = strings.ToLower(part)
	for _, tag := range tags {
		for _, op := range tag.Operations {
			blob := strings.ToLower(tag.Name + " " + op.Path + " " + op.Summary)
			if strings.Contains(blob, part) {
				return tag.Name, op.Path
			}
		}
	}
	return "", ""
}

func mentionsSecurity(doc map[string]any) bool {
	raw, err := json.Marshal(doc["paths"])
	return err == nil && strings.Contains(string(raw), "security")
}

func renderAPIMap(loginPath string, fields []uiParam, access, refresh string, auth bool, notePath, noteTag, analyticsPath, analyticsTag string) string {
	fieldsJSON, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		fieldsJSON = []byte("[]")
	}
	boolText := "false"
	if auth {
		boolText = "true"
	}
	return `import type { Param } from "../api/catalog"

export const loginPath = ` + jsonString(loginPath) + `
export const loginFields: Param[] = ` + string(fieldsJSON) + `
export const accessTokenField = ` + jsonString(access) + `
export const refreshTokenField = ` + jsonString(refresh) + `
export const authRequired = ` + boolText + `
export const notificationPath = ` + jsonString(notePath) + `
export const notificationTag = ` + jsonString(noteTag) + `
export const analyticsPath = ` + jsonString(analyticsPath) + `
export const analyticsTag = ` + jsonString(analyticsTag) + `
`
}

func jsonString(value string) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return `""`
	}
	return string(raw)
}

func enterpriseReadme(tags []uiTag, loginPath, access, refresh, notePath, analyticsPath string, security bool) string {
	var buf strings.Builder
	buf.WriteString("# Service management\n\n")
	buf.WriteString("Frontend for the services published by the OpenAPI document in spec/doc.json.\n\n")
	buf.WriteString("## Run\n\n")
	buf.WriteString("cp .env.example .env\n\n")
	buf.WriteString("npm install\n\n")
	buf.WriteString("npm run dev\n\n")
	buf.WriteString("Production check:\n\n")
	buf.WriteString("npx tsc --noEmit\n\n")
	buf.WriteString("npm run build\n\n")
	buf.WriteString("npm run preview -- --host 127.0.0.1 --port 4173\n\n")
	buf.WriteString("Set VITE_API_BASE_URL in .env. The default is http://localhost:7500. No secrets belong in this repository.\n\n")
	buf.WriteString("## Modules\n\n")
	for _, tag := range tags {
		fmt.Fprintf(&buf, "- %s (%d operations)\n", tag.Name, len(tag.Operations))
	}
	buf.WriteString("\nEach module uses the shared list, create, detail, edit, and delete flow. The screen follows the operations in the catalog, so a method that the spec does not publish has no button.\n\n")
	buf.WriteString("## Limitations\n\n")
	if loginPath == "" {
		buf.WriteString("- The spec has no POST path ending in /login. The login screen stores a bearer token locally and does not call an invented login endpoint.\n")
	} else {
		fmt.Fprintf(&buf, "- Login calls %s. ", loginPath)
		if access == "" {
			buf.WriteString("The spec does not define an access_token property, so a successful response is shown and no token is assumed.\n")
		} else {
			fmt.Fprintf(&buf, "The %s value is stored in local storage and sent as Authorization: Bearer.\n", access)
		}
	}
	if refresh != "" {
		buf.WriteString("- The token schema includes refresh_token. The login request schema does not document a field for sending it back, so the value is stored and no refresh call is invented.\n")
	}
	if notePath == "" {
		buf.WriteString("- No notification path is documented, so the shell has no notification inbox.\n")
	}
	if analyticsPath == "" {
		buf.WriteString("- No analytics endpoint is documented. The dashboard chart counts operations in the spec. Resource figures come from list responses and are labeled as calculated.\n")
	} else {
		fmt.Fprintf(&buf, "- Analytics path %s is linked from the dashboard. Its payload is not reshaped into invented metrics.\n", analyticsPath)
	}
	buf.WriteString("- The spec does not publish a role or permission catalog. After a session exists, every documented service is shown. Actions follow the operation method.\n")
	buf.WriteString("- Stream endpoints are sent as text/plain from the selected file. The spec does not define a multipart field name.\n")
	buf.WriteString("- OAuth redirect paths are opened in the browser. The provider handshake stays on the backend.\n")
	buf.WriteString("- Required page and size fields start at 1 and 20 in the form. Those are form defaults, not values declared by the API.\n")
	if security {
		buf.WriteString("- Operations reference security schemes, and this document does not define their header format. The client sends the access token as a bearer Authorization header.\n")
	}
	return buf.String()
}

const enterprisePackageJSON = `{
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
    "axios": "^1.7.9",
    "class-variance-authority": "^0.7.1",
    "clsx": "^2.1.1",
    "lucide-react": "^0.469.0",
    "react": "^18.3.1",
    "react-dom": "^18.3.1",
    "react-hook-form": "^7.54.2",
    "react-router-dom": "^6.28.1",
    "recharts": "^2.15.0",
    "tailwind-merge": "^2.6.0",
    "zod": "^3.24.1"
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

const enterpriseIndexHTML = `<!doctype html>
<html lang="en">
  <head>
    <meta charset="UTF-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1.0" />
    <title>Services</title>
    <script>
      try {
        if (localStorage.getItem("pg_theme") === "dark") document.documentElement.classList.add("dark")
      } catch (e) {}
    </script>
  </head>
  <body>
    <div id="root"></div>
    <script type="module" src="/src/main.tsx"></script>
  </body>
</html>
`

const enterpriseIndexCSS = `@import "tailwindcss";
@custom-variant dark (&:where(.dark, .dark *));
`

const enterpriseEnvTS = `export const apiBaseUrl = import.meta.env.VITE_API_BASE_URL || "http://localhost:7500"
`

const enterpriseMainTSX = `import { StrictMode } from "react"
import { createRoot } from "react-dom/client"
import { BrowserRouter } from "react-router-dom"
import { App } from "./App"
import { AppProviders } from "./app/providers"
import "./index.css"

const root = document.getElementById("root")
if (!root) {
  throw new Error("root element missing")
}

createRoot(root).render(
  <StrictMode>
    <BrowserRouter>
      <AppProviders>
        <App />
      </AppProviders>
    </BrowserRouter>
  </StrictMode>,
)
`

const enterpriseClientReexport = `export { ApiError, api, callOperation, errorText } from "../lib/api-client"
`

const enterpriseOperations = `export { ApiError, api, bodyFrom, callOperation, errorText } from "../lib/api-client"
`

const enterpriseQueryClient = `import { QueryClient } from "@tanstack/react-query"

export const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 30000,
      retry: 1,
      refetchOnWindowFocus: false,
    },
  },
})
`

const enterprisePermissions = `const accessKey = "pg_access_token"
const refreshKey = "pg_refresh_token"

export function readAccessToken() {
  return localStorage.getItem(accessKey) ?? ""
}

export function readRefreshToken() {
  return localStorage.getItem(refreshKey) ?? ""
}

export function writeSession(access: string, refresh: string) {
  if (access.trim() === "") localStorage.removeItem(accessKey)
  else localStorage.setItem(accessKey, access.trim())
  if (refresh.trim() === "") localStorage.removeItem(refreshKey)
  else localStorage.setItem(refreshKey, refresh.trim())
}

export function clearSession() {
  localStorage.removeItem(accessKey)
  localStorage.removeItem(refreshKey)
}

export function hasSession() {
  return readAccessToken() !== ""
}
`

const enterpriseProviders = `import type { ReactNode } from "react"
import { QueryClientProvider } from "@tanstack/react-query"
import { ToastProvider } from "../components/shared/kit"
import { queryClient } from "../lib/query-client"

export function AppProviders({ children }: { children: ReactNode }) {
  return (
    <QueryClientProvider client={queryClient}>
      <ToastProvider>{children}</ToastProvider>
    </QueryClientProvider>
  )
}
`
