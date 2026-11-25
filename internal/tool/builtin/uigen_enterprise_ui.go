package builtin

const enterpriseAppTSX = `import { lazy, Suspense } from "react"
import { useQuery } from "@tanstack/react-query"
import { Navigate, Route, Routes } from "react-router-dom"
import { services } from "./api/catalog"
import { AppShell } from "./components/layout/AppShell"
import { PageLoader } from "./components/shared/kit"
import { authRequired } from "./config/api-map"

const LoginPage = lazy(() => import("./features/auth/LoginPage").then((mod) => ({ default: mod.LoginPage })))
const ForbiddenPage = lazy(() => import("./features/auth/LoginPage").then((mod) => ({ default: mod.ForbiddenPage })))
const DashboardPage = lazy(() => import("./features/dashboard/DashboardPage").then((mod) => ({ default: mod.DashboardPage })))
const ServicePage = lazy(() => import("./features/services/ServicePage").then((mod) => ({ default: mod.ServicePage })))

export function App() {
  const catalog = useQuery({
    queryKey: ["catalog"],
    queryFn: async () => services,
    staleTime: Infinity,
  })
  const tags = catalog.data ?? services
  return (
    <div className="min-h-screen bg-slate-50 text-slate-900 sm:bg-slate-50 xl:bg-slate-50 dark:bg-slate-950 dark:text-slate-100">
      <Suspense fallback={<PageLoader />}>
        <Routes>
          <Route path="/login" element={<LoginPage />} />
          <Route path="/forbidden" element={<ForbiddenPage />} />
          <Route element={<AppShell services={tags} authRequired={authRequired} />}>
            <Route path="/" element={<DashboardPage services={tags} />} />
            <Route path="/services/:tag" element={<ServicePage />} />
            <Route path="*" element={<Navigate to="/" replace />} />
          </Route>
        </Routes>
      </Suspense>
    </div>
  )
}
`

const enterpriseRecords = `export function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

export function unwrapData(payload: unknown): unknown {
  if (isRecord(payload) && "data" in payload) return payload.data
  return payload
}

export function rowsFrom(payload: unknown): Record<string, unknown>[] {
  const value = unwrapData(payload)
  if (!Array.isArray(value)) return []
  return value.filter(isRecord)
}

export function objectFrom(payload: unknown): Record<string, unknown> | null {
  const value = unwrapData(payload)
  if (isRecord(value)) return value
  return null
}

export function readTotal(payload: unknown): number | null {
  const nested = isRecord(payload) ? payload.data : null
  const sources = [payload, nested]
  for (const source of sources) {
    if (!isRecord(source)) continue
    for (const key of ["total", "count", "total_count", "totalCount"]) {
      if (typeof source[key] === "number") return source[key]
    }
  }
  return null
}

export function readField(payload: unknown, key: string): string {
  if (!key || !isRecord(payload)) return ""
  const direct = payload[key]
  if (typeof direct === "string" && direct !== "") return direct
  if (isRecord(payload.data) && typeof payload.data[key] === "string") return payload.data[key]
  return ""
}

export function countFlag(records: Record<string, unknown>[], want: boolean): number | null {
  let seen = false
  let total = 0
  for (const row of records) {
    if (typeof row.active !== "boolean") continue
    seen = true
    if (row.active === want) total += 1
  }
  return seen ? total : null
}
`

const enterpriseSchema = `import { z } from "zod"
import type { Operation, Param } from "../../api/catalog"

export function fieldSchema(param: Param): z.ZodType<string> {
  let schema: z.ZodType<string> = z.string()
  if (param.required) schema = z.string().min(1, param.name + " is required")
  if (param.type === "integer" || param.type === "number") {
    schema = schema.refine((value) => value === "" || /^-?\d+(\.\d+)?$/.test(value), { message: param.name + " must be a number" })
  }
  return schema
}

export function buildSchema(op: Operation) {
  const shape: Record<string, z.ZodType<string>> = {}
  for (const param of op.params) shape[param.name] = fieldSchema(param)
  return z.object(shape)
}

export function defaultValues(op: Operation): Record<string, string> {
  const values: Record<string, string> = {}
  for (const param of op.params) {
    if (param.type === "boolean") values[param.name] = "false"
    else if (param.name === "page") values[param.name] = "1"
    else if (param.name === "size") values[param.name] = "20"
    else values[param.name] = ""
  }
  return values
}

export function payloadValue(param: Param, value: string): unknown {
  if (param.type === "integer" || param.type === "number") return Number(value)
  if (param.type === "boolean") return value === "true"
  if (param.type === "array" || param.type === "object") return JSON.parse(value || (param.type === "array" ? "[]" : "{}"))
  if (param.format === "date-time" && value.length === 16) return new Date(value).toISOString()
  return value
}
`

const enterpriseAPIClient = `import axios from "axios"
import type { Operation, Param } from "../api/catalog"
import { apiBaseUrl } from "../config/env"
import { clearSession, readAccessToken } from "./permissions"
import { payloadValue } from "../features/services/schema"

export class ApiError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.name = "ApiError"
    this.status = status
  }
}

export const api = axios.create({ baseURL: apiBaseUrl, timeout: 30000 })

api.interceptors.request.use((config) => {
  const token = readAccessToken()
  const url = String(config.url ?? "")
  if (token && url.indexOf("/login") === -1) {
    config.headers.Authorization = token.indexOf("Bearer ") === 0 ? token : "Bearer " + token
  }
  return config
})

api.interceptors.response.use(
  (response) => response,
  (error: unknown) => {
    if (axios.isAxiosError(error)) {
      const status = error.response?.status ?? 0
      if (status === 401 && window.location.pathname !== "/login") {
        clearSession()
        window.location.assign("/login")
      }
      const data = error.response?.data
      const detail = typeof data === "string" ? data : JSON.stringify(data ?? error.message)
      return Promise.reject(new ApiError(status, (status === 0 ? "Network" : String(status)) + " " + detail))
    }
    return Promise.reject(error)
  },
)

export function errorText(error: unknown) {
  if (error instanceof Error) return error.message
  return "Request failed"
}

export async function callOperation(op: Operation, values: Record<string, string>, fileText = "") {
  let path = op.path
  const params: Record<string, string | number | boolean> = {}
  for (const param of op.params) {
    const value = values[param.name] ?? ""
    if (param.in === "path") path = path.split("{" + param.name + "}").join(encodeURIComponent(value))
    if (param.in === "query" && value !== "") {
      const next = payloadValue(param, value)
      if (typeof next === "string" || typeof next === "number" || typeof next === "boolean") params[param.name] = next
    }
  }
  if (op.method === "GET" && path.indexOf("/oauth/") >= 0) {
    const search = new URLSearchParams()
    for (const [key, value] of Object.entries(params)) search.set(key, String(value))
    const qs = search.toString()
    window.location.assign(apiBaseUrl + path + (qs ? "?" + qs : ""))
    return "Redirecting to the identity provider"
  }
  const response = await api.request({
    url: path,
    method: op.method,
    params,
    data: requestBody(op, values, fileText),
    headers: op.stream ? { "Content-Type": "text/plain" } : undefined,
  })
  if (typeof response.data === "string") return response.data
  return JSON.stringify(response.data, null, 2)
}

function requestBody(op: Operation, values: Record<string, string>, fileText: string): unknown {
  if (op.stream) return fileText
  const fields = op.params.filter((param) => param.in === "body")
  if (fields.length === 0) return undefined
  const payload: Record<string, unknown> = {}
  for (const field of fields) {
    const value = values[field.name] ?? ""
    if (field.type === "boolean") {
      payload[field.name] = value === "true"
      continue
    }
    if (value === "") continue
    payload[field.name] = payloadValue(field, value)
  }
  return payload
}

export function bodyFrom(fields: Param[], values: Record<string, string>) {
  return requestBody({ method: "POST", path: "", summary: "", params: fields }, values, "")
}
`
