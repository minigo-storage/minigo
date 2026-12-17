export type Data = Record<string, any>;
export class ApiError extends Error {
  status: number;
  code: string;

  constructor(message: string, status: number, code = "") {
    super(message);
    this.status = status;
    this.code = code;
  }
}
export const base = new URL(document.baseURI).pathname.replace(/\/?$/, "/");
export function url(path: string, query: Data = {}) {
  const u = new URL(`${base}api/v1${path}`, window.location.origin);
  Object.entries(query).forEach(([k, v]) => {
    if (v !== undefined && v !== null) u.searchParams.set(k, String(v));
  });
  return u.toString();
}
let anonymous = false;
export function setAnonymous(value: boolean) {
  anonymous = value;
}
export async function api<T = Data>(
  path: string,
  method = "GET",
  body?: unknown,
  query?: Data,
  signal?: AbortSignal,
): Promise<T> {
  const headers: Record<string, string> = {};
  if (method !== "GET" && !(body instanceof FormData))
    headers["Content-Type"] = "application/json";
  if (anonymous) headers["X-Anonymous"] = "1";
  const res = await fetch(url(path, query), {
    method,
    signal,
    credentials: "same-origin",
    cache: "no-store",
    headers,
    body:
      body === undefined
        ? undefined
        : body instanceof FormData
          ? body
          : JSON.stringify(body),
  });
  const text = await res.text();
  let data: any;
  try {
    data = text ? JSON.parse(text) : {};
  } catch {
    data = text;
  }
  if (!res.ok) {
    if (
      (res.status === 401 || data?.message === "invalid session") &&
      path !== "/session" &&
      path !== "/login"
    )
      window.dispatchEvent(new Event("session-expired"));
    throw new ApiError(
      data?.detailedMessage ||
        data?.message ||
        `Request failed (${res.status})`,
      res.status,
      data?.code || "",
    );
  }
  return data as T;
}
const compile = (pattern: string) =>
  new RegExp(
    "^" +
      pattern
        .replace(/[.+^${}()|[\]\\]/g, "\\$&")
        .replace(/\*/g, ".*")
        .replace(/\?/g, ".") +
      "$",
  );

const rules = new WeakMap<
  Data,
  { name: string; resource: RegExp; actions: RegExp[] }[]
>();
export function can(session: Data, action: string, resource = "*") {
  if (session.anonymous)
    return ["s3:GetObject", "s3:ListBucket", "s3:PutObject"].includes(action);
  const target = resource.startsWith("arn:")
    ? resource
    : `arn:aws:s3:::${resource}`;

  const permissions = session.permissions;
  if (!permissions) return false;
  let compiled = rules.get(permissions);
  if (!compiled) {
    compiled = Object.entries(permissions).map(([name, actions]) => ({
      name,
      resource: compile(name),
      actions: (actions as string[]).map(compile),
    }));
    rules.set(permissions, compiled);
  }
  return compiled.some(
    ({ name, resource: pattern, actions }) =>
      (resource === "*" ||
        (name === "console-ui" && action.startsWith("admin:")) ||
        pattern.test(target) ||
        pattern.test(target + "/*")) &&
      actions.some((item) => item.test(action)),
  );
}
const formats = [0, 1].map(
  (maximumFractionDigits) =>
    new Intl.NumberFormat(undefined, { maximumFractionDigits }),
);
const dateFormat = new Intl.DateTimeFormat(undefined, {
  dateStyle: "medium",
  timeStyle: "short",
});
export function bytes(n?: number) {
  if (n === undefined || n === null) return "—";
  if (!n) return "0 B";
  const i = Math.min(Math.floor(Math.log(n) / Math.log(1024)), 5);
  return `${formats[i ? 1 : 0].format(n / 1024 ** i)} ${["B", "KB", "MB", "GB", "TB", "PB"][i]}`;
}
export function date(value?: string) {
  if (!value) return "—";
  const d = new Date(value);
  return Number.isNaN(d.getTime()) ? "—" : dateFormat.format(d);
}

// One worker owns each key for the whole batch, so repeated keys retain
// upload order while independent files can use concurrent connections.
export async function uploadFiles(
  files: File[],
  prefix: string,
  send: (file: File, key: string) => Promise<void>,
  progress: (count: number) => void,
) {
  const groups = new Map<string, File[]>();
  for (const file of files) {
    const key = prefix + (file.webkitRelativePath || file.name);
    if (!groups.has(key)) groups.set(key, []);
    groups.get(key)!.push(file);
  }
  const queue = groups.entries(),
    failures: string[] = [];
  let completed = 0;
  async function worker() {
    for (const [key, group] of queue) {
      for (const file of group) {
        try {
          await send(file, key);
        } catch (e) {
          failures.push(key + ": " + (e as Error).message);
        }
        progress(++completed);
      }
    }
  }
  await Promise.all(Array.from({ length: Math.min(4, groups.size) }, worker));
  return failures;
}

export const enc = encodeURIComponent;
