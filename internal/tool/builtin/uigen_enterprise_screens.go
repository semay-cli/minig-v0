package builtin

const enterpriseShell = `import { useEffect, useState } from "react"
import { NavLink, Outlet, useLocation } from "react-router-dom"
import { LogOut, Menu, Moon, Sun } from "lucide-react"
import type { ServiceTag } from "../../api/catalog"
import { notificationTag } from "../../config/api-map"
import { Breadcrumbs, PermissionGuard, ProtectedRoute, ResponsiveDrawer, SearchInput } from "../shared/kit"
import { Button } from "../ui/button"
import { clearSession, hasSession, readRefreshToken } from "../../lib/permissions"

export function AppShell({ services, authRequired }: { services: ServiceTag[]; authRequired: boolean }) {
  const location = useLocation()
  const [open, setOpen] = useState(false)
  const [collapsed, setCollapsed] = useState(localStorage.getItem("pg_sidebar") === "collapsed")
  const [query, setQuery] = useState("")
  const [accountOpen, setAccountOpen] = useState(false)
  const [dark, setDark] = useState(document.documentElement.classList.contains("dark"))
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key === "Escape") setAccountOpen(false)
    }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  }, [])
  if (authRequired && !hasSession()) return <ProtectedRoute required>{null}</ProtectedRoute>
  const visible = services.filter((service) => service.name.toLowerCase().indexOf(query.trim().toLowerCase()) >= 0)
  const parts = location.pathname.split("/").filter(Boolean)
  const crumbs = [{ label: "Home", to: "/" }]
  if (parts[0] === "services" && parts[1]) crumbs.push({ label: decodeTag(parts[1]), to: location.pathname })
  return (
    <div className="min-h-screen overflow-x-hidden">
      <ResponsiveDrawer open={open} collapsed={collapsed} onClose={() => setOpen(false)}>
        <div className="flex items-center justify-between px-3 py-3">
          {collapsed ? <span className="text-sm font-semibold">S</span> : <span className="text-sm font-semibold">Services</span>}
          <Button variant="ghost" className="hidden md:inline-flex" onClick={() => {
            const next = !collapsed
            setCollapsed(next)
            localStorage.setItem("pg_sidebar", next ? "collapsed" : "open")
          }}>{collapsed ? "Show" : "Hide"}</Button>
        </div>
        <div className="px-3 pb-3 md:hidden">
          <SearchInput id="service-search-mobile" label="Search services" value={query} placeholder="Filter modules" onChange={setQuery} />
        </div>
        <nav className="flex-1 space-y-1 overflow-y-auto px-2 pb-4" aria-label="Services">
          <NavLink to="/" onClick={() => setOpen(false)} className={({ isActive }) => navClass(isActive)}>{collapsed ? "H" : "Dashboard"}</NavLink>
          {visible.map((service) => (
            <NavLink key={service.name} to={"/services/" + encodeURIComponent(service.name)} onClick={() => setOpen(false)} className={({ isActive }) => navClass(isActive)} title={service.name}>
              {collapsed ? service.name.slice(0, 1) : service.name}
            </NavLink>
          ))}
        </nav>
      </ResponsiveDrawer>
      <div className={collapsed ? "md:pl-16" : "md:pl-64"}>
        <header className="sticky top-0 z-10 flex h-14 items-center gap-2 border-b border-slate-200 bg-white/90 px-3 backdrop-blur dark:border-slate-800 dark:bg-slate-950/90 sm:px-4">
          <Button variant="outline" size="icon" className="md:hidden" aria-label="Open menu" onClick={() => setOpen(true)}><Menu className="h-4 w-4" /></Button>
          <Breadcrumbs items={crumbs} />
          <div className="ml-auto hidden w-64 lg:block">
            <SearchInput id="service-search" label="Search services" value={query} placeholder="Filter modules" onChange={setQuery} />
          </div>
          {notificationTag ? <NavLink to={"/services/" + encodeURIComponent(notificationTag)} className="text-sm underline-offset-2 hover:underline">Notifications</NavLink> : null}
          <Button variant="outline" size="icon" aria-label={dark ? "Use light theme" : "Use dark theme"} onClick={() => {
            const next = !document.documentElement.classList.contains("dark")
            document.documentElement.classList.toggle("dark", next)
            localStorage.setItem("pg_theme", next ? "dark" : "light")
            setDark(next)
          }}>{dark ? <Sun className="h-4 w-4" /> : <Moon className="h-4 w-4" />}</Button>
          <div className="relative">
            <Button variant="outline" aria-expanded={accountOpen} aria-haspopup="menu" onClick={() => setAccountOpen((value) => !value)}>Account</Button>
            {accountOpen ? (
              <div role="menu" className="absolute right-0 mt-2 w-56 rounded-xl border border-slate-200 bg-white p-3 text-sm dark:border-slate-800 dark:bg-slate-900">
                <p>{hasSession() ? "Signed in" : "No session"}</p>
                {readRefreshToken() ? <p className="mt-2 text-xs text-slate-500">A refresh token is stored. The login schema has no field for sending it back.</p> : null}
                <PermissionGuard>
                  <Button className="mt-3 w-full" variant="outline" onClick={() => { clearSession(); window.location.assign("/login") }}><LogOut className="mr-2 h-4 w-4" />Log out</Button>
                </PermissionGuard>
              </div>
            ) : null}
          </div>
        </header>
        <main className="mx-auto w-full max-w-7xl px-3 py-4 sm:px-6 sm:py-6 lg:px-8 xl:py-8">
          <ProtectedRoute required={authRequired}><Outlet /></ProtectedRoute>
        </main>
      </div>
    </div>
  )
}

function navClass(active: boolean) {
  return "flex min-h-11 items-center rounded-md px-3 text-sm " + (active ? "bg-slate-900 text-white dark:bg-slate-100 dark:text-slate-900" : "hover:bg-slate-100 dark:hover:bg-slate-800")
}

function decodeTag(value: string) {
  try { return decodeURIComponent(value) } catch { return value }
}
`

const enterpriseLogin = `import { useState } from "react"
import { Link, useNavigate } from "react-router-dom"
import type { Operation } from "../../api/catalog"
import { accessTokenField, authRequired, loginFields, loginPath, refreshTokenField } from "../../config/api-map"
import { PageHeader } from "../../components/shared/kit"
import { useToast } from "../../components/shared/kit"
import { Button } from "../../components/ui/button"
import { Card, CardContent, CardHeader } from "../../components/ui/card"
import { Input } from "../../components/ui/input"
import { api, bodyFrom, errorText } from "../../services/operations"
import { readField } from "../../lib/records"
import { writeSession } from "../../lib/permissions"
import { buildSchema, defaultValues } from "../services/schema"
import { useForm } from "react-hook-form"

export function LoginPage() {
  if (!loginPath) return <TokenLogin />
  return <SchemaLogin />
}

function SchemaLogin() {
  const navigate = useNavigate()
  const toast = useToast()
  const [pending, setPending] = useState(false)
  const [message, setMessage] = useState("")
  const op: Operation = { method: "POST", path: loginPath, summary: "Login", params: loginFields }
  const form = useForm<Record<string, string>>({ defaultValues: defaultValues(op) })
  return (
    <div className="mx-auto flex min-h-screen w-full max-w-lg items-center px-4 py-8">
      <Card className="w-full">
        <CardHeader>
          <PageHeader title="Sign in" subtitle={loginPath} />
        </CardHeader>
        <CardContent>
          <form className="space-y-3" onSubmit={form.handleSubmit(async (values) => {
            const parsed = buildSchema(op).safeParse(values)
            if (!parsed.success) {
              setMessage(parsed.error.issues[0]?.message ?? "Check the form")
              return
            }
            setPending(true)
            setMessage("")
            try {
              const response = await api.post(loginPath, bodyFrom(loginFields, values))
              if (!accessTokenField) {
                setMessage("The response did not declare an access token field.")
                return
              }
              const access = readField(response.data, accessTokenField)
              if (!access) throw new Error("Login response did not include " + accessTokenField)
              writeSession(access, refreshTokenField ? readField(response.data, refreshTokenField) : "")
              toast("Signed in")
              navigate("/")
            } catch (error) {
              setMessage(errorText(error))
            } finally {
              setPending(false)
            }
          })}>
            {loginFields.map((field) => (
              <label key={field.name} className="block text-sm">
                <span className="mb-1 block font-medium">{field.name}{field.required ? " *" : ""}</span>
                <Input value={form.watch(field.name) ?? ""} onChange={(event) => form.setValue(field.name, event.target.value, { shouldDirty: true })} type={field.type === "integer" || field.type === "number" ? "number" : field.name.indexOf("secret") >= 0 ? "password" : "text"} />
              </label>
            ))}
            {message ? <p className="text-sm text-red-600" role="alert">{message}</p> : null}
            <Button type="submit" disabled={pending}>{pending ? "Signing in" : "Sign in"}</Button>
          </form>
          {!authRequired ? <Link className="mt-4 inline-block text-sm underline" to="/">Continue without a session</Link> : null}
        </CardContent>
      </Card>
    </div>
  )
}

function TokenLogin() {
  const navigate = useNavigate()
  const [token, setToken] = useState("")
  return (
    <div className="mx-auto flex min-h-screen w-full max-w-lg items-center px-4 py-8">
      <Card className="w-full">
        <CardHeader>
          <PageHeader title="Sign in" subtitle="This spec has no POST login path. Paste a bearer token if you have one." />
        </CardHeader>
        <CardContent className="space-y-3">
          <Input value={token} onChange={(event) => setToken(event.target.value)} aria-label="Bearer token" />
          <Button onClick={() => { writeSession(token, ""); navigate("/") }}>Save token</Button>
        </CardContent>
      </Card>
    </div>
  )
}

export function ForbiddenPage() {
  return (
    <div className="mx-auto max-w-lg px-4 py-16">
      <PageHeader title="Forbidden" subtitle="The API refused this session for that operation." />
      <Link className="mt-4 inline-block text-sm underline" to="/">Back to dashboard</Link>
    </div>
  )
}
`

const enterpriseDashboard = `import { Link } from "react-router-dom"
import { Bar, BarChart, ResponsiveContainer, Tooltip, XAxis, YAxis } from "recharts"
import type { ServiceTag } from "../../api/catalog"
import { analyticsTag } from "../../config/api-map"
import { authRequired } from "../../config/api-map"
import { PageHeader, StatsCard, EmptyState, ErrorState, LoadingSkeleton } from "../../components/shared/kit"
import { useResourceCounts, type CountRow } from "../../hooks/useResourceCounts"
import { hasSession } from "../../lib/permissions"

export function DashboardPage({ services }: { services: ServiceTag[] }) {
  const counts = useResourceCounts(services, !authRequired || hasSession())
  const rows = services.map((service) => ({ name: service.name, operations: service.operations.length }))
  const operationTotal = rows.reduce((sum, row) => sum + row.operations, 0)
  const data = counts.data ?? []
  const resourceTotal = sumNumbers(data, "total")
  const activeTotal = sumNumbers(data, "active")
  const inactiveTotal = sumNumbers(data, "inactive")
  return (
    <div className="space-y-6">
      <PageHeader title="Dashboard" subtitle="Catalog figures are calculated from the OpenAPI document. Resource figures come from list responses." />
      <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
        <StatsCard label="Services" value={String(services.length)} note="Calculated from API tags" />
        <StatsCard label="Operations" value={String(operationTotal)} note="Calculated from documented paths" />
        <StatsCard label="Resource total" value={resourceTotal == null ? "Unavailable" : String(resourceTotal)} note={resourceTotal == null ? "List responses did not include a total field" : "Sum of total fields on list responses"} />
        <StatsCard label="Active / inactive" value={activeTotal == null ? "Unavailable" : String(activeTotal) + " / " + String(inactiveTotal ?? 0)} note="Calculated from the active field on the first page" />
      </div>
      <section className="rounded-xl border border-slate-200 bg-white p-4 dark:border-slate-800 dark:bg-slate-900">
        <h2 className="text-base font-semibold">Operation distribution</h2>
        <p className="mb-4 text-xs text-slate-500">Calculated from the API catalog, not from live records.</p>
        <div className="h-80 w-full">
          <ResponsiveContainer width="100%" height="100%">
            <BarChart data={rows}>
              <XAxis dataKey="name" interval={0} angle={-40} textAnchor="end" height={90} tick={{ fontSize: 11 }} />
              <YAxis allowDecimals={false} />
              <Tooltip />
              <Bar dataKey="operations" fill="#334155" />
            </BarChart>
          </ResponsiveContainer>
        </div>
      </section>
      {analyticsTag ? <Link className="inline-block text-sm underline" to={"/services/" + encodeURIComponent(analyticsTag)}>Open documented analytics service</Link> : <p className="text-sm text-slate-500">No analytics endpoint is documented, so there is no trend chart of historical records.</p>}
      {counts.isLoading ? <LoadingSkeleton /> : null}
      {counts.isError ? <ErrorState title="Resource counts failed" body="The list requests could not be completed." onRetry={() => void counts.refetch()} /> : null}
      {counts.isSuccess && data.length === 0 ? <EmptyState title="No collection endpoints" body="No GET collection in the catalog can be called with page and size only." /> : null}
      {data.some((row) => row.preview) ? (
        <section className="space-y-2">
          <h2 className="text-base font-semibold">First row from each list</h2>
          <p className="text-xs text-slate-500">This is the first object in the list response, not a history feed.</p>
          <ul className="space-y-2">
            {data.filter((row) => row.preview).map((row) => (
              <li key={row.name} className="rounded-xl border border-slate-200 p-3 text-sm dark:border-slate-800">
                <Link className="font-medium underline" to={"/services/" + encodeURIComponent(row.name)}>{row.name}</Link>
                <pre className="mt-2 overflow-x-auto whitespace-pre-wrap break-words text-xs">{JSON.stringify(row.preview, null, 2)}</pre>
              </li>
            ))}
          </ul>
        </section>
      ) : null}
      <section>
        <h2 className="mb-2 text-base font-semibold">Open a service</h2>
        <div className="flex flex-wrap gap-2">
          {services.map((service) => <Link key={service.name} className="rounded-md border border-slate-200 px-3 py-2 text-sm hover:bg-slate-50 dark:border-slate-700 dark:hover:bg-slate-900" to={"/services/" + encodeURIComponent(service.name)}>{service.name}</Link>)}
        </div>
      </section>
    </div>
  )
}

function sumNumbers(rows: CountRow[], key: "total" | "active" | "inactive") {
  let seen = false
  let total = 0
  for (const row of rows) {
    const value = row[key]
    if (typeof value !== "number") continue
    seen = true
    total += value
  }
  return seen ? total : null
}
`

const enterpriseServicePage = `import { useEffect, useState } from "react"
import { Link, useParams } from "react-router-dom"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { useForm } from "react-hook-form"
import { services, type Operation, type Param, type ServiceTag } from "../../api/catalog"
import { ConfirmDialog, DataTable, DataTableToolbar, EmptyState, ErrorState, FilterDropdown, FormField, FormSection, LoadingSkeleton, PageHeader, Pagination, SearchInput, controlClass, useToast } from "../../components/shared/kit"
import { Button } from "../../components/ui/button"
import { useServiceQuery } from "../../hooks/useServiceQuery"
import { isRecord, objectFrom, readTotal, rowsFrom } from "../../lib/records"
import { callOperation, errorText } from "../../services/operations"
import { buildSchema, defaultValues } from "./schema"
import { authRequired } from "../../config/api-map"
import { hasSession } from "../../lib/permissions"

export function ServicePage() {
  const params = useParams()
  const tag = decodeTag(params.tag ?? "")
  const service = services.find((item) => item.name === tag)
  const [index, setIndex] = useState(0)
  const [prefill, setPrefill] = useState<Record<string, string> | null>(null)
  const [armDelete, setArmDelete] = useState(false)
  if (!service) return <EmptyState title="Unknown service" body="This name is not a tag in the API catalog." />
  const op = service.operations[index]
  if (!op) return <EmptyState title="No operations" body="This tag has no HTTP operations in the spec." />
  return (
    <div className="space-y-4">
      <PageHeader title={service.name} subtitle={String(service.operations.length) + " documented operations"} />
      <FormField label="Operation">
        <select className={controlClass} value={String(index)} onChange={(event) => { setIndex(Number(event.target.value)); setPrefill(null); setArmDelete(false) }}>
          {service.operations.map((item, itemIndex) => <option key={item.method + item.path} value={itemIndex}>{item.method} {item.path}</option>)}
        </select>
      </FormField>
      <OperationForm key={op.method + op.path + String(armDelete)} op={op} service={service} prefill={prefill} armDelete={armDelete} onOpen={(next, values, arm) => { setIndex(next); setPrefill(values); setArmDelete(arm) }} />
    </div>
  )
}

function OperationForm({ op, service, prefill, armDelete, onOpen }: { op: Operation; service: ServiceTag; prefill: Record<string, string> | null; armDelete: boolean; onOpen: (index: number, values: Record<string, string>, arm: boolean) => void }) {
  const toast = useToast()
  const client = useQueryClient()
  const defaults = { ...defaultValues(op), ...(prefill ?? {}) }
  const form = useForm<Record<string, string>>({ defaultValues: defaults })
  const values = form.watch()
  const valid = buildSchema(op).safeParse(values).success
  const query = useServiceQuery(service.name, op, values, valid)
  const [fileText, setFileText] = useState("")
  const [confirm, setConfirm] = useState(armDelete)
  const mutation = useMutation({
    mutationFn: (input: { values: Record<string, string>; fileText: string }) => callOperation(op, input.values, input.fileText),
    onSuccess: async () => {
      await client.invalidateQueries({ queryKey: ["service", service.name] })
      await client.invalidateQueries({ queryKey: ["resource-counts"] })
      toast("Request completed")
    },
  })
  useEffect(() => {
    const onLeave = (event: BeforeUnloadEvent) => {
      if (form.formState.isDirty) {
        event.preventDefault()
        event.returnValue = ""
      }
    }
    window.addEventListener("beforeunload", onLeave)
    return () => window.removeEventListener("beforeunload", onLeave)
  }, [form.formState.isDirty])
  const text = op.method === "GET" ? query.data : mutation.data
  const failure = op.method === "GET" ? query.error : mutation.error
  const view = present(text)
  const page = Number(values.page || "1")
  const size = Number(values.size || "20")
  const searchName = op.params.find((param) => param.in === "query" && (param.name === "name" || param.name === "search" || param.name === "q"))
  const filters = op.params.filter((param) => param.in === "query" && param.name !== "page" && param.name !== "size" && param.name !== searchName?.name)
  const pathFields = op.params.filter((param) => param.in === "path")
  const bodyFields = op.params.filter((param) => param.in === "body")
  const getter = service.operations.find((item) => item.method === "GET" && item.path === op.path)
  async function submit(next = values) {
    const parsed = buildSchema(op).safeParse(next)
    if (!parsed.success) {
      toast(parsed.error.issues[0]?.message ?? "Check the form", "err")
      return
    }
    if (op.method === "DELETE" && !confirm) {
      setConfirm(true)
      return
    }
    try {
      await mutation.mutateAsync({ values: next, fileText })
      setConfirm(false)
    } catch (error) {
      toast(errorText(error), "err")
    }
  }
  return (
    <div className="space-y-4">
      <DataTableToolbar>
        <div className="grid flex-1 gap-3 sm:grid-cols-2">
          {searchName ? <SearchInput id={"search-" + searchName.name} label={searchName.name} value={values[searchName.name] ?? ""} placeholder={"Filter by " + searchName.name} onChange={(value) => form.setValue(searchName.name, value, { shouldDirty: true })} /> : null}
          {filters.map((param) => param.enum && param.enum.length > 0 ? <FilterDropdown key={param.name} id={param.name} label={param.name} value={values[param.name] ?? ""} options={param.enum} onChange={(value) => form.setValue(param.name, value, { shouldDirty: true })} /> : null)}
        </div>
        <div className="flex flex-wrap gap-2">
          {op.method === "GET" ? <Button variant="outline" onClick={() => void query.refetch()} disabled={query.isFetching}>Refresh</Button> : null}
          {getter && (op.method === "PATCH" || op.method === "PUT") ? <Button variant="outline" onClick={() => void loadCurrent(getter, values, form.setValue, toast)}>Load current record</Button> : null}
        </div>
      </DataTableToolbar>
      {op.params.some((param) => param.name === "page" || param.name === "size") ? <Pagination page={Number.isFinite(page) ? page : 1} size={Number.isFinite(size) ? size : 20} total={view ? readTotal(safeParse(view.raw)) : null} onPage={(next) => form.setValue("page", String(next), { shouldDirty: true })} onSize={(next) => form.setValue("size", String(next), { shouldDirty: true })} /> : null}
      <form className="space-y-4" onSubmit={(event) => { event.preventDefault(); void submit() }}>
        {pathFields.length > 0 ? <FormSection title="Identity">{pathFields.map((param) => <Field key={param.name} param={param} value={values[param.name] ?? ""} onChange={(value) => form.setValue(param.name, value, { shouldDirty: true })} />)}</FormSection> : null}
        {bodyFields.length > 0 ? <FormSection title="Request">{bodyFields.map((param) => <Field key={param.name} param={param} value={values[param.name] ?? ""} onChange={(value) => form.setValue(param.name, value, { shouldDirty: true })} />)}</FormSection> : null}
        {filters.some((param) => !param.enum || param.enum.length === 0) ? <FormSection title="Filters">{filters.filter((param) => !param.enum || param.enum.length === 0).map((param) => <Field key={param.name} param={param} value={values[param.name] ?? ""} onChange={(value) => form.setValue(param.name, value, { shouldDirty: true })} />)}</FormSection> : null}
        {op.stream ? <FormField label="File"><input className={controlClass} type="file" onChange={async (event) => { const file = event.target.files?.[0]; setFileText(file ? await file.text() : "") }} /><span className="text-xs text-slate-500">Sent as text/plain. The spec does not define a multipart field.</span></FormField> : null}
        <div className="flex flex-wrap gap-2">
          <Button type="submit" disabled={mutation.isPending}>{mutation.isPending ? "Working" : op.method === "DELETE" ? "Delete" : "Submit"}</Button>
          <Button type="button" variant="outline" onClick={() => form.reset(defaults)}>Cancel</Button>
        </div>
      </form>
      {op.method === "GET" && query.isLoading ? <LoadingSkeleton /> : null}
      {failure ? <ErrorState title="Request failed" body={errorText(failure)} onRetry={() => { if (op.method === "GET") void query.refetch() }} /> : null}
      {failure && errorText(failure).indexOf("403") === 0 ? <Link className="text-sm underline" to="/forbidden">Open the forbidden page</Link> : null}
      {op.method === "GET" && query.isSuccess && view && view.rows.length === 0 && !view.object ? <EmptyState title="No records" body="This response did not include any rows." /> : null}
      {view && view.rows.length > 0 ? <DataTable rows={view.rows} actions={(row) => <RowActions service={service} row={row} onOpen={onOpen} />} /> : null}
      {view && view.object ? <Detail object={view.object} /> : null}
      {view && !view.object && view.rows.length === 0 && text ? <pre className="overflow-x-auto whitespace-pre-wrap break-words rounded-xl border border-slate-200 p-3 text-xs dark:border-slate-800">{text}</pre> : null}
      <ConfirmDialog open={confirm} title={"Delete " + op.path} body={"This sends " + op.method + " " + op.path + " for " + pathFields.map((param) => param.name + "=" + (values[param.name] ?? "")).join(", ")} confirmLabel="Delete" pending={mutation.isPending} onCancel={() => setConfirm(false)} onConfirm={() => void submit(values)} />
    </div>
  )
}

function Field({ param, value, onChange }: { param: Param; value: string; onChange: (value: string) => void }) {
  const label = param.name + (param.required ? " *" : "")
  if (param.type === "boolean") {
    return <FormField label={label}><input type="checkbox" checked={value === "true"} onChange={(event) => onChange(event.target.checked ? "true" : "false")} /></FormField>
  }
  if (param.enum && param.enum.length > 0) {
    return <FilterDropdown id={"field-" + param.name} label={label} value={value} options={param.enum} onChange={onChange} />
  }
  if (param.name.endsWith("_id")) return <RelatedOrText param={param} value={value} onChange={onChange} />
  const type = param.type === "integer" || param.type === "number" ? "number" : param.format === "date" ? "date" : param.format === "date-time" ? "datetime-local" : "text"
  if (param.type === "object" || param.type === "array") {
    return <FormField label={label}><textarea className={controlClass + " h-24 py-2"} value={value} onChange={(event) => onChange(event.target.value)} /></FormField>
  }
  return <FormField label={label}><input className={controlClass} type={type} value={value} onChange={(event) => onChange(event.target.value)} /></FormField>
}

function RelatedOrText({ param, value, onChange }: { param: Param; value: string; onChange: (value: string) => void }) {
  const op = relatedList(param)
  const query = useQuery({
    queryKey: ["related", param.name, op?.path],
    enabled: Boolean(op && (!authRequired || hasSession())),
    queryFn: async () => {
      if (!op) return "[]"
      return callOperation(op, defaultValues(op))
    },
  })
  let options: { value: string; label: string }[] = []
  if (query.data) {
    try {
      options = rowsFrom(JSON.parse(query.data) as unknown).map((row) => {
        const id = row[param.name] ?? row.id
        const label = row.name ?? row.email ?? row.title ?? id
        return { value: id == null ? "" : String(id), label: label == null ? "" : String(label) }
      }).filter((item) => item.value !== "")
    } catch { options = [] }
  }
  if (options.length === 0) return <FormField label={param.name}><input className={controlClass} value={value} onChange={(event) => onChange(event.target.value)} /></FormField>
  return (
    <FormField label={param.name}>
      <select className={controlClass} value={value} onChange={(event) => onChange(event.target.value)}>
        <option value="">Select</option>
        {options.map((item) => <option key={item.value} value={item.value}>{item.label}</option>)}
      </select>
    </FormField>
  )
}

function RowActions({ service, row, onOpen }: { service: ServiceTag; row: Record<string, unknown>; onOpen: (index: number, values: Record<string, string>, arm: boolean) => void }) {
  const detail = findAction(service, "GET", row)
  const edit = findAction(service, "PATCH", row) ?? findAction(service, "PUT", row)
  const remove = findAction(service, "DELETE", row)
  return (
    <>
      {detail ? <Button variant="outline" onClick={() => onOpen(detail.index, detail.values, false)}>Details</Button> : null}
      {edit ? <Button variant="outline" onClick={() => onOpen(edit.index, edit.values, false)}>Edit</Button> : null}
      {remove ? <Button variant="outline" onClick={() => onOpen(remove.index, remove.values, true)}>Delete</Button> : null}
    </>
  )
}

function Detail({ object }: { object: Record<string, unknown> }) {
  const tables = Object.entries(object).filter((entry) => Array.isArray(entry[1]) && entry[1].every(isRecord))
  const fields = Object.entries(object).filter((entry) => !Array.isArray(entry[1]))
  return (
    <div className="space-y-4">
      <dl className="grid gap-2 sm:grid-cols-2">
        {fields.map(([key, value]) => <div key={key} className="rounded-lg border border-slate-200 p-3 text-sm dark:border-slate-800"><dt className="font-medium">{key}</dt><dd className="mt-1 break-words">{value == null ? "empty" : typeof value === "object" ? JSON.stringify(value) : String(value)}</dd></div>)}
      </dl>
      {tables.map(([key, value]) => <section key={key}><h3 className="mb-2 text-sm font-semibold">{key}</h3><DataTable rows={(value as unknown[]).filter(isRecord)} /></section>)}
    </div>
  )
}

function present(text: string | undefined) {
  if (!text) return null
  try {
    const parsed: unknown = JSON.parse(text)
    const rows = rowsFrom(parsed)
    if (rows.length > 0) return { rows, object: null as Record<string, unknown> | null, raw: text }
    return { rows, object: objectFrom(parsed), raw: text }
  } catch {
    return { rows: [] as Record<string, unknown>[], object: null, raw: text }
  }
}

function safeParse(text: string): unknown {
  try { return JSON.parse(text) as unknown } catch { return null }
}

function findAction(service: ServiceTag, method: string, row: Record<string, unknown>) {
  for (let index = 0; index < service.operations.length; index += 1) {
    const op = service.operations[index]
    if (op.method !== method) continue
    if (method === "GET" && op.path.indexOf("{") === -1) continue
    const values = valuesFor(op, row)
    if (values) return { index, values }
  }
  return null
}

function valuesFor(op: Operation, row: Record<string, unknown>) {
  const values = defaultValues(op)
  for (const param of op.params) {
    let raw = row[param.name]
    if (raw == null && param.name.endsWith("_id")) raw = row.id
    if (param.in === "path" && (raw == null || String(raw) === "")) return null
    if (raw != null && typeof raw !== "object") values[param.name] = String(raw)
  }
  return values
}

function relatedList(param: Param) {
  if (!param.name.endsWith("_id")) return undefined
  const stem = param.name.slice(0, -3).toLowerCase()
  const service = services.find((item) => item.name.toLowerCase().replace(/s$/, "") === stem)
  return service?.operations.find((op) => op.method === "GET" && op.path.indexOf("{") === -1 && op.params.every((item) => !item.required || item.name === "page" || item.name === "size"))
}

async function loadCurrent(getter: Operation, values: Record<string, string>, setValue: (name: string, value: string, options: { shouldDirty: boolean }) => void, toast: (text: string, tone?: "ok" | "err") => void) {
  const parsed = buildSchema(getter).safeParse({ ...defaultValues(getter), ...values })
  if (!parsed.success) {
    toast("Fill the identity fields before loading the record", "err")
    return
  }
  try {
    const text = await callOperation(getter, values)
    const object = objectFrom(JSON.parse(text) as unknown)
    if (!object) throw new Error("Response was not an object")
    for (const param of getter.params) {
      if (object[param.name] == null || typeof object[param.name] === "object") continue
      setValue(param.name, String(object[param.name]), { shouldDirty: true })
    }
    toast("Loaded the current record")
  } catch (error) {
    toast(errorText(error), "err")
  }
}

function decodeTag(value: string) {
  try { return decodeURIComponent(value) } catch { return value }
}
`
