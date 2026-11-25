package builtin

const enterpriseServiceHook = `import { useQuery } from "@tanstack/react-query"
import type { Operation } from "../api/catalog"
import { callOperation } from "../services/operations"

export function useServiceQuery(tag: string, op: Operation | undefined, values: Record<string, string>, enabled: boolean) {
  return useQuery({
    queryKey: ["service", tag, op?.method, op?.path, values],
    enabled: Boolean(enabled && op && op.method === "GET"),
    queryFn: () => {
      if (!op) throw new Error("missing operation")
      return callOperation(op, values)
    },
  })
}
`

const enterpriseCountsHook = `import { useQuery } from "@tanstack/react-query"
import type { ServiceTag } from "../api/catalog"
import { defaultValues } from "../features/services/schema"
import { countFlag, readTotal, rowsFrom } from "../lib/records"
import { callOperation, errorText } from "../services/operations"

export type CountRow = {
  name: string
  total: number | null
  sample: number | null
  active: number | null
  inactive: number | null
  preview: Record<string, unknown> | null
  error?: string
}

export function useResourceCounts(services: ServiceTag[], enabled: boolean) {
  return useQuery({
    queryKey: ["resource-counts", services.map((item) => item.name).join(",")],
    enabled,
    queryFn: () => loadCounts(services),
  })
}

async function loadCounts(services: ServiceTag[]): Promise<CountRow[]> {
  const rows: CountRow[] = []
  for (const service of services) {
    const op = service.operations.find((item) => item.method === "GET" && item.path.indexOf("{") === -1 && item.params.every((param) => !param.required || param.name === "page" || param.name === "size"))
    if (!op) continue
    try {
      const text = await callOperation(op, defaultValues(op))
      const parsed: unknown = JSON.parse(text)
      const records = rowsFrom(parsed)
      rows.push({
        name: service.name,
        total: readTotal(parsed),
        sample: records.length,
        active: countFlag(records, true),
        inactive: countFlag(records, false),
        preview: records[0] ?? null,
      })
    } catch (error) {
      rows.push({ name: service.name, total: null, sample: null, active: null, inactive: null, preview: null, error: errorText(error) })
    }
  }
  return rows
}
`

const enterpriseButton = `import { Slot } from "@radix-ui/react-slot"
import { cva, type VariantProps } from "class-variance-authority"
import type { ButtonHTMLAttributes } from "react"
import { cn } from "../../lib/utils"

const buttonVariants = cva(
  "inline-flex items-center justify-center rounded-md text-sm font-medium transition-colors focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-slate-900 disabled:pointer-events-none disabled:opacity-50 dark:focus-visible:outline-slate-100",
  {
    variants: {
      variant: {
        default: "bg-slate-900 text-white hover:bg-slate-800 dark:bg-slate-100 dark:text-slate-900 dark:hover:bg-white",
        outline: "border border-slate-200 bg-white hover:bg-slate-100 dark:border-slate-700 dark:bg-slate-900 dark:text-slate-100 dark:hover:bg-slate-800",
        ghost: "hover:bg-slate-100 dark:hover:bg-slate-800",
      },
      size: {
        default: "h-10 px-4 py-2",
        icon: "h-10 w-10",
      },
    },
    defaultVariants: { variant: "default", size: "default" },
  },
)

type ButtonProps = ButtonHTMLAttributes<HTMLButtonElement> & VariantProps<typeof buttonVariants> & { asChild?: boolean }

export function Button({ className, variant, size, asChild = false, ...props }: ButtonProps) {
  const classes = cn(buttonVariants({ variant, size }), className)
  if (asChild) return <Slot className={classes} {...props} />
  return <button className={classes} {...props} />
}
`

const enterpriseCard = `import type { HTMLAttributes } from "react"
import { cn } from "../../lib/utils"

export function Card({ className, ...props }: HTMLAttributes<HTMLDivElement>) {
  return <div className={cn("rounded-xl border border-slate-200 bg-white dark:border-slate-800 dark:bg-slate-900", className)} {...props} />
}

export function CardHeader({ className, ...props }: HTMLAttributes<HTMLDivElement>) {
  return <div className={cn("flex flex-col gap-1 p-4 sm:p-6", className)} {...props} />
}

export function CardTitle({ className, ...props }: HTMLAttributes<HTMLHeadingElement>) {
  return <h2 className={cn("text-lg font-semibold tracking-tight sm:text-xl", className)} {...props} />
}

export function CardContent({ className, ...props }: HTMLAttributes<HTMLDivElement>) {
  return <div className={cn("p-4 pt-0 sm:p-6 sm:pt-0", className)} {...props} />
}
`

const enterpriseInput = `import { forwardRef, type InputHTMLAttributes } from "react"
import { cn } from "../../lib/utils"

export const Input = forwardRef<HTMLInputElement, InputHTMLAttributes<HTMLInputElement>>(function Input({ className, ...props }, ref) {
  return (
    <input
      ref={ref}
      className={cn("flex h-10 w-full rounded-md border border-slate-200 bg-white px-3 text-sm text-slate-900 outline-none focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-slate-900 dark:border-slate-700 dark:bg-slate-950 dark:text-slate-100", className)}
      {...props}
    />
  )
})
`

const enterpriseKit = `import { createContext, useContext, useEffect, useState, type ReactNode } from "react"
import { Link, Navigate } from "react-router-dom"
import { hasSession } from "../../lib/permissions"
import { cn } from "../../lib/utils"
import { Button } from "../ui/button"

export const controlClass = "flex h-10 w-full rounded-md border border-slate-200 bg-white px-3 text-sm text-slate-900 dark:border-slate-700 dark:bg-slate-950 dark:text-slate-100"

export function PageHeader({ title, subtitle, actions }: { title: string; subtitle?: string; actions?: ReactNode }) {
  return (
    <div className="flex flex-col gap-3 sm:flex-row sm:items-end sm:justify-between">
      <div className="min-w-0">
        <h1 className="text-xl font-semibold tracking-tight sm:text-2xl">{title}</h1>
        {subtitle ? <p className="mt-1 text-sm text-slate-600 dark:text-slate-300">{subtitle}</p> : null}
      </div>
      {actions ? <div className="flex flex-wrap gap-2">{actions}</div> : null}
    </div>
  )
}

export function PageLoader() {
  return (
    <div className="space-y-3 p-4" role="status" aria-live="polite">
      <div className="h-8 w-48 animate-pulse rounded-md bg-slate-200 dark:bg-slate-800" />
      <div className="h-40 animate-pulse rounded-xl bg-slate-200 dark:bg-slate-800" />
    </div>
  )
}

export function LoadingSkeleton() {
  return (
    <div className="space-y-2" aria-hidden="true">
      <div className="h-10 animate-pulse rounded-md bg-slate-200 dark:bg-slate-800" />
      <div className="h-24 animate-pulse rounded-md bg-slate-200 dark:bg-slate-800" />
    </div>
  )
}

export function EmptyState({ title, body }: { title: string; body: string }) {
  return (
    <div className="rounded-xl border border-dashed border-slate-300 px-4 py-8 text-center dark:border-slate-700">
      <p className="font-medium">{title}</p>
      <p className="mt-1 text-sm text-slate-600 dark:text-slate-300">{body}</p>
    </div>
  )
}

export function ErrorState({ title, body, onRetry }: { title: string; body: string; onRetry?: () => void }) {
  return (
    <div className="rounded-xl border border-red-200 bg-red-50 px-4 py-4 text-sm text-red-800 dark:border-red-900 dark:bg-red-950 dark:text-red-100" role="alert">
      <p className="font-medium">{title}</p>
      <p className="mt-1 break-words">{body}</p>
      {onRetry ? <Button className="mt-3" variant="outline" onClick={onRetry}>Try again</Button> : null}
    </div>
  )
}

export function StatusBadge({ value }: { value: string }) {
  const on = value === "true" || value === "active"
  return <span className={cn("inline-flex rounded-full px-2 py-0.5 text-xs", on ? "bg-emerald-100 text-emerald-800" : "bg-slate-100 text-slate-700 dark:bg-slate-800 dark:text-slate-200")}>{value}</span>
}

export function StatsCard({ label, value, note }: { label: string; value: string; note: string }) {
  return (
    <section className="rounded-xl border border-slate-200 bg-white p-4 dark:border-slate-800 dark:bg-slate-900">
      <p className="text-sm text-slate-500">{label}</p>
      <p className="mt-2 text-2xl font-semibold tracking-tight">{value}</p>
      <p className="mt-2 text-xs text-slate-500">{note}</p>
    </section>
  )
}

export function SearchInput({ id, label, value, placeholder, onChange }: { id: string; label: string; value: string; placeholder: string; onChange: (value: string) => void }) {
  return (
    <label className="block min-w-0 text-sm" htmlFor={id}>
      <span className="mb-1 block font-medium">{label}</span>
      <input id={id} value={value} placeholder={placeholder} onChange={(event) => onChange(event.target.value)} className={controlClass} />
    </label>
  )
}

export function FilterDropdown({ id, label, value, options, onChange }: { id: string; label: string; value: string; options: string[]; onChange: (value: string) => void }) {
  return (
    <label className="block text-sm" htmlFor={id}>
      <span className="mb-1 block font-medium">{label}</span>
      <select id={id} value={value} onChange={(event) => onChange(event.target.value)} className={controlClass}>
        <option value="">Any</option>
        {options.map((option) => <option key={option} value={option}>{option}</option>)}
      </select>
    </label>
  )
}

export function FormField({ label, error, children }: { label: string; error?: string; children: ReactNode }) {
  return (
    <label className="block space-y-1 text-sm">
      <span className="font-medium">{label}</span>
      {children}
      {error ? <span className="block text-xs text-red-600">{error}</span> : null}
    </label>
  )
}

export function FormSection({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section className="space-y-3">
      <h3 className="text-sm font-semibold text-slate-700 dark:text-slate-200">{title}</h3>
      <div className="grid gap-3 sm:grid-cols-2">{children}</div>
    </section>
  )
}

export function DataTableToolbar({ children }: { children: ReactNode }) {
  return <div className="flex flex-col gap-3 lg:flex-row lg:items-end lg:justify-between">{children}</div>
}

export function Pagination({ page, size, total, onPage, onSize }: { page: number; size: number; total: number | null; onPage: (page: number) => void; onSize: (size: number) => void }) {
  const sizes = [10, 20, 50, 100]
  const known = total != null && size > 0 ? page * size >= total : false
  return (
    <div className="flex flex-wrap items-center gap-2">
      <Button variant="outline" onClick={() => onPage(Math.max(1, page - 1))} disabled={page <= 1}>Previous</Button>
      <span className="text-sm">Page {page}</span>
      <Button variant="outline" onClick={() => onPage(page + 1)} disabled={known}>Next</Button>
      <label className="flex items-center gap-2 text-sm">
        Page size
        <select value={size} onChange={(event) => onSize(Number(event.target.value))} className="h-10 rounded-md border border-slate-200 bg-white px-2 dark:border-slate-700 dark:bg-slate-950">
          {sizes.map((item) => <option key={item} value={item}>{item}</option>)}
        </select>
      </label>
    </div>
  )
}

export function ConfirmDialog({ open, title, body, confirmLabel, pending, onConfirm, onCancel }: { open: boolean; title: string; body: string; confirmLabel: string; pending: boolean; onConfirm: () => void; onCancel: () => void }) {
  useEffect(() => {
    if (!open) return
    const onKey = (event: KeyboardEvent) => {
      if (event.key === "Escape") onCancel()
    }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  }, [open, onCancel])
  if (!open) return null
  return (
    <div className="fixed inset-0 z-50 flex items-end justify-center bg-black/40 p-4 sm:items-center">
      <div role="dialog" aria-modal="true" aria-labelledby="confirm-title" className="w-full max-w-md rounded-xl border border-slate-200 bg-white p-4 dark:border-slate-800 dark:bg-slate-900">
        <h2 id="confirm-title" className="text-lg font-semibold">{title}</h2>
        <p className="mt-2 text-sm text-slate-600 dark:text-slate-300">{body}</p>
        <div className="mt-4 flex justify-end gap-2">
          <Button variant="outline" onClick={onCancel} autoFocus>Cancel</Button>
          <Button onClick={onConfirm} disabled={pending}>{pending ? "Working" : confirmLabel}</Button>
        </div>
      </div>
    </div>
  )
}

function cellText(value: unknown) {
  if (typeof value === "boolean") return <StatusBadge value={value ? "active" : "inactive"} />
  if (typeof value === "string" && (value === "active" || value === "inactive")) return <StatusBadge value={value} />
  if (value == null) return "empty"
  if (typeof value === "object") return JSON.stringify(value)
  return String(value)
}

export function DataTable({ rows, actions }: { rows: Record<string, unknown>[]; actions?: (row: Record<string, unknown>) => ReactNode }) {
  if (rows.length === 0) return null
  const columns = Object.keys(rows[0])
  return (
    <div>
      <div className="hidden overflow-x-auto md:block">
        <table className="w-full border-collapse text-left text-sm">
          <thead>
            <tr className="border-b border-slate-200 dark:border-slate-800">
              {columns.map((column) => <th key={column} className="px-2 py-2 font-medium">{column}</th>)}
              {actions ? <th className="px-2 py-2 font-medium">Actions</th> : null}
            </tr>
          </thead>
          <tbody>
            {rows.map((row, index) => (
              <tr key={index} className="border-b border-slate-100 dark:border-slate-800">
                {columns.map((column) => <td key={column} className="max-w-xs truncate px-2 py-2">{cellText(row[column])}</td>)}
                {actions ? <td className="px-2 py-2"><div className="flex flex-wrap gap-2">{actions(row)}</div></td> : null}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <div className="space-y-3 md:hidden">
        {rows.map((row, index) => (
          <article key={index} className="rounded-xl border border-slate-200 p-3 dark:border-slate-800">
            {columns.map((column) => (
              <p key={column} className="break-words text-sm"><span className="font-medium">{column}: </span>{cellText(row[column])}</p>
            ))}
            {actions ? <div className="mt-3 flex flex-wrap gap-2">{actions(row)}</div> : null}
          </article>
        ))}
      </div>
    </div>
  )
}

export function Breadcrumbs({ items }: { items: { label: string; to?: string }[] }) {
  return (
    <nav aria-label="Breadcrumb" className="min-w-0 truncate text-sm text-slate-600 dark:text-slate-300">
      {items.map((item, index) => (
        <span key={item.label}>
          {index > 0 ? <span className="px-1">/</span> : null}
          {item.to ? <Link className="underline-offset-2 hover:underline" to={item.to}>{item.label}</Link> : <span>{item.label}</span>}
        </span>
      ))}
    </nav>
  )
}

export function ResponsiveDrawer({ open, collapsed, onClose, children }: { open: boolean; collapsed: boolean; onClose: () => void; children: ReactNode }) {
  const width = collapsed ? "md:w-16" : "md:w-64"
  const shown = open ? "fixed inset-y-0 left-0 z-40 flex w-72 " : "hidden "
  return (
    <>
      {open ? <button className="fixed inset-0 z-30 bg-black/40 md:hidden" aria-label="Close menu" onClick={onClose} /> : null}
      <aside className={shown + "flex-col border-r border-slate-200 bg-white md:fixed md:z-20 md:flex md:h-screen " + width + " dark:border-slate-800 dark:bg-slate-950"}>
        {children}
      </aside>
    </>
  )
}

export function ProtectedRoute({ required, children }: { required: boolean; children: ReactNode }) {
  if (required && !hasSession()) return <Navigate to="/login" replace />
  return <>{children}</>
}

export function PermissionGuard({ children }: { children: ReactNode }) {
  if (!hasSession()) return null
  return <>{children}</>
}

type ToastItem = { id: number; text: string; tone: "ok" | "err" }

const ToastContext = createContext<(text: string, tone?: "ok" | "err") => void>(() => undefined)

export function ToastProvider({ children }: { children: ReactNode }) {
  const [items, setItems] = useState<ToastItem[]>([])
  function push(text: string, tone: "ok" | "err" = "ok") {
    const id = Date.now() + items.length
    setItems((current) => [...current, { id, text, tone }])
    window.setTimeout(() => setItems((current) => current.filter((item) => item.id !== id)), 4000)
  }
  return (
    <ToastContext.Provider value={push}>
      {children}
      <div className="fixed bottom-4 right-4 z-50 flex w-[min(100%-2rem,24rem)] flex-col gap-2">
        {items.map((item) => (
          <p key={item.id} role="status" className={item.tone === "err" ? "rounded-md border border-red-200 bg-white px-3 py-2 text-sm text-red-700" : "rounded-md border border-slate-200 bg-white px-3 py-2 text-sm dark:border-slate-700 dark:bg-slate-900"}>{item.text}</p>
        ))}
      </div>
    </ToastContext.Provider>
  )
}

export function useToast() {
  return useContext(ToastContext)
}
`
