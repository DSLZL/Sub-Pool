import { oc } from "@orpc/contract";
import { z } from "zod";

export const authVersion = "auth-v2";
export const timestamp = z.iso.datetime({ offset: false, local: false, precision: null })
  .regex(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,9})?Z$/);
export const authErrorData = z.strictObject({ retry_at: timestamp.nullable() });
export const passwordChangeRequired = z.strictObject({
  defined: z.literal(true), code: z.literal("PASSWORD_CHANGE_REQUIRED"), status: z.literal(403),
  message: z.string().max(512), data: authErrorData,
});
const base = oc.errors({
  BAD_REQUEST: { status: 400, data: authErrorData },
  UNAUTHORIZED: { status: 401, data: authErrorData },
  FORBIDDEN: { status: 403, data: authErrorData },
  PASSWORD_CHANGE_REQUIRED: { status: 403, data: authErrorData },
  SOURCE_BLOCKED: { status: 403, data: authErrorData },
  TOO_MANY_REQUESTS: { status: 429, data: authErrorData },
  INTERNAL_SERVER_ERROR: { status: 500, data: authErrorData },
});

export const identity = z.strictObject({
  id: z.string().regex(/^[A-Za-z0-9_-]{22}$/),
  username: z.string().regex(/^[a-z0-9][a-z0-9._-]{2,63}$/),
  role: z.enum(["admin", "user"]),
  revision: z.string().regex(/^[1-9]\d{0,18}$/),
});
function orderedUTC(value: string) {
  const fraction = value[19] === "." ? value.slice(20, -1) : "";
  return value.slice(0, 19) + "." + fraction.padEnd(9, "0") + "Z";
}
export const session = z.strictObject({
  user: identity,
  must_change_password: z.boolean().optional(),
  created_at: timestamp, idle_expires_at: timestamp, absolute_expires_at: timestamp, server_time: timestamp,
}).refine(value => {
  const created = orderedUTC(value.created_at), idle = orderedUTC(value.idle_expires_at);
  const absolute = orderedUTC(value.absolute_expires_at), now = orderedUTC(value.server_time);
  return created < idle && idle <= absolute && created <= now && now < idle;
}, "Session deadlines are inconsistent");

export const currentPassword = z.string().min(1).max(128);
export const newPassword = currentPassword.refine(value => {
  return [...value].length >= 10 && new TextEncoder().encode(value).length <= 128
    && /[A-Za-z]/.test(value) && /[0-9]/.test(value);
}, "Password needs at least ten characters including a letter and digit");
const empty = z.strictObject({});
export const authOutputs = {
  login: session, session, renew: session,
  logout: z.strictObject({ logged_out: z.literal(true) }),
  password: z.strictObject({ password_changed: z.literal(true), sessions_revoked: z.literal(true) }),
};
export const authContract = {
  login: base.route({ method: "POST", path: "/api/v1/auth/login" })
    .input(z.strictObject({ username: z.string().min(3).max(256), password: currentPassword })).output(session),
  current: base.route({ method: "GET", path: "/api/v1/auth/session" }).input(empty).output(session),
  renew: base.route({ method: "POST", path: "/api/v1/auth/renew" }).input(empty).output(session),
  logout: base.route({ method: "POST", path: "/api/v1/auth/logout" }).input(empty)
    .output(authOutputs.logout),
  changePassword: base.route({ method: "POST", path: "/api/v1/auth/password" })
    .input(z.strictObject({ current_password: currentPassword, new_password: newPassword }))
    .output(authOutputs.password),
};

export type Session = z.infer<typeof session>;
