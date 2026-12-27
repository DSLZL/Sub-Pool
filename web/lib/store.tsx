"use client";

import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { usePathname } from "next/navigation";
import { createAuthClient, createConnectionClient, createUsersClient, observePasswordChangeRequired } from "@sub-pool/contracts/client";
import type { SystemSettings } from "@sub-pool/contracts/connection";
import { initialAuth, SessionController, type AuthSnapshot } from "@/lib/session";
import { useHelpData } from "@/lib/use-help-data";
import { usageCalendar } from "@sub-pool/contracts/participants";

export type Toast = { id: number; tone: "ok" | "bad" | "warn" | "info" | "unk"; title: string; body?: string };

type LocalRead = "settings" | "accounts" | "participants" | "connection" | "write-grants";
type ReadEntry = { epoch: number; abort: AbortController; storedAt: number | null; result: Promise<unknown> };
const focusInterval = 30_000;

type AppState = {
  isAdmin: boolean;
  userName: string;
  auth: AuthSnapshot;
  signIn: (username: string, password: string) => Promise<boolean>;
  signOut: () => Promise<boolean>;
  changePassword: (current: string, next: string) => Promise<boolean>;
  refreshSession: () => Promise<void>;
  timezone: string | null;
  displayTimezone: string | null | undefined;
  settingsRevision: string | null;
  settingsSavedAt: string | null;
  refreshSettings: () => Promise<void>;
  readSettings: (force?: boolean) => Promise<SystemSettings>;
  readLocal: <T>(key: LocalRead, read: (signal: AbortSignal) => Promise<T>, force?: boolean) => Promise<T>;
  invalidateLocal: (key: LocalRead) => void;
  focusRevision: number;
  theme: "light" | "dark";
  toggleTheme: () => void;
  toasts: Toast[];
  toast: (t: Omit<Toast, "id">) => void;
  dismiss: (id: number) => void;
  help: ReturnType<typeof useHelpData>;
};

const Ctx = createContext<AppState | null>(null);

function safeGet(key: string): string | null {
  try { return window.localStorage.getItem(key); } catch { return null; }
}
function safeSet(key: string, value: string) {
  try { window.localStorage.setItem(key, value); } catch { /* Local preferences may be unavailable. */ }
}

export function AppProvider({ children }: { children: React.ReactNode }) {
  const pathname = usePathname();
  return pathname === "/demo" ? children : <SessionAppProvider>{children}</SessionAppProvider>;
}

function SessionAppProvider({ children }: { children: React.ReactNode }) {
  const channel = useRef<BroadcastChannel | null>(null);
  const initialSettings = useRef<{ signal: AbortSignal; result: Promise<SystemSettings | null> } | null>(null);
  const [controller] = useState<SessionController>(() => new SessionController(
    () => createAuthClient(window.location.origin),
    signal => {
      const origin = window.location.origin;
      if (controller.getSnapshot().epoch === initialAuth.epoch) {
        const result = createConnectionClient(origin).settings({}, { signal }).catch(() => null);
        initialSettings.current = { signal, result };
      }
      return createUsersClient(origin).access({}, { signal });
    },
    event => {
      if (channel.current) channel.current.postMessage(event);
      else safeSet("sp.auth.invalidate", `${event}:${Date.now()}:${Math.random()}`);
    },
  ));
  const auth = useSyncExternalStore(controller.subscribe, controller.getSnapshot, () => initialAuth);
  const [focusRevision, setFocusRevision] = useState(0);
  const help = useHelpData(auth, controller, focusRevision);
  const [theme, setTheme] = useState<"light" | "dark">("light");
  const [toastState, setToasts] = useState<{ epoch: number; items: Toast[] }>({ epoch: 0, items: [] });
  const [settingsState, setSettingsState] = useState<{ epoch: number; timezone: string | null; revision: string | null; savedAt: string | null }>({ epoch: -1, timezone: null, revision: null, savedAt: null });
  const localReads = useRef(new Map<LocalRead, ReadEntry>());
  const invalidateLocal = useCallback((key: LocalRead) => {
    localReads.current.get(key)?.abort.abort();
    localReads.current.delete(key);
  }, []);
  const readLocal = useCallback(<T,>(key: LocalRead, read: (signal: AbortSignal) => Promise<T>, force = false): Promise<T> => {
    const before = controller.getSnapshot();
    if (before.status !== "authenticated") return Promise.reject(new Error("Session is unavailable"));
    const active = localReads.current.get(key);
    if (!force && active?.epoch === before.epoch && (active.storedAt === null || Date.now() - active.storedAt < focusInterval)) {
      return active.result as Promise<T>;
    }
    invalidateLocal(key);
    const abort = new AbortController();
    const result = Promise.resolve().then(() => read(abort.signal)).then(value => {
      const current = controller.getSnapshot();
      if (abort.signal.aborted || current.status !== "authenticated" || current.epoch !== before.epoch) throw new Error("Read scope changed");
      entry.storedAt = Date.now();
      return value;
    }).catch(error => {
      if (localReads.current.get(key) === entry) localReads.current.delete(key);
      throw error;
    });
    const entry: ReadEntry = { epoch: before.epoch, abort, storedAt: null, result };
    localReads.current.set(key, entry);
    return result;
  }, [controller, invalidateLocal]);

  const readSettings = useCallback((force = false) => {
    const epoch = controller.getSnapshot().epoch;
    return readLocal("settings", async signal => {
      try {
        const pending = initialSettings.current;
        initialSettings.current = null;
        const preloaded = !force && epoch === initialAuth.epoch + 1 && pending && !pending.signal.aborted
          ? await pending.result : null;
        signal.throwIfAborted();
        const settings = preloaded && !pending?.signal.aborted
          ? preloaded : await createConnectionClient(window.location.origin).settings({}, { signal });
        usageCalendar(settings.timezone);
        if (!signal.aborted && controller.getSnapshot().epoch === epoch) {
          setSettingsState({ epoch, timezone: settings.timezone, revision: settings.revision, savedAt: settings.saved_at });
        }
        return settings;
      } catch (error) {
        if (!signal.aborted && controller.getSnapshot().epoch === epoch) setSettingsState({ epoch, timezone: null, revision: null, savedAt: null });
        throw error;
      }
    }, force);
  }, [controller, readLocal]);
  const refreshSettings = useCallback(async () => { await readSettings(true).catch(() => undefined); }, [readSettings]);

  useEffect(() => {
    if (auth.status === "authenticated") void readSettings().catch(() => undefined);
    return () => {
      for (const [key, entry] of localReads.current) if (entry.epoch === auth.epoch) invalidateLocal(key);
    };
  }, [auth.status, auth.epoch, readSettings, invalidateLocal]);

  useEffect(() => {
    const t = safeGet("sp.theme");
    if (t === "light" || t === "dark") setTheme(t);
    else if (window.matchMedia?.("(prefers-color-scheme: dark)").matches) setTheme("dark");
    const receive = (event: unknown) => {
      if (event === "refresh") void controller.revalidateIdentity();
      else if (event === "clear") controller.invalidate("unknown");
    };
    try {
      if (typeof BroadcastChannel !== "undefined") {
        channel.current = new BroadcastChannel("sub-pool-auth");
        channel.current.onmessage = event => receive(event.data);
      }
    } catch { channel.current = null; }
    const storage = (event: StorageEvent) => {
      if (event.key === "sp.auth.invalidate") receive(event.newValue?.split(":")[0]);
    };
    let lastFocus = Date.now(), alive = true, hidden = document.visibilityState !== "visible";
    const identity = window.setInterval(() => {
      const current = controller.getSnapshot();
      if (document.visibilityState === "visible" && current.status === "authenticated" && !current.busy) void controller.refresh();
    }, 15_000);
    const focus = () => {
      const now = Date.now(), before = controller.getSnapshot();
      if (document.visibilityState !== "visible") { hidden = true; return; }
      if (before.busy || !hidden && now - lastFocus < focusInterval) return;
      hidden = false;
      lastFocus = now;
      void controller.refresh().then(() => {
        const after = controller.getSnapshot();
        if (!alive || after.status !== "authenticated" || before.epoch !== after.epoch) return;
        void refreshSettings();
        setFocusRevision(revision => revision + 1);
      });
    };
    const activity = (event: Event) => {
      if (event.isTrusted && document.visibilityState === "visible") void controller.activity();
    };
    const stopObserving = observePasswordChangeRequired(origin => {
      if (origin === window.location.origin && controller.getSnapshot().status === "authenticated") void controller.refresh();
    });
    window.addEventListener("storage", storage);
    window.addEventListener("focus", focus);
    document.addEventListener("visibilitychange", focus);
    window.addEventListener("pointerdown", activity, { passive: true });
    window.addEventListener("keydown", activity);
    void controller.refresh();
    return () => {
      alive = false;
      window.clearInterval(identity);
      stopObserving();
      controller.dispose();
      channel.current?.close(); channel.current = null;
      window.removeEventListener("storage", storage);
      window.removeEventListener("focus", focus);
      document.removeEventListener("visibilitychange", focus);
      window.removeEventListener("pointerdown", activity);
      window.removeEventListener("keydown", activity);
    };
  }, [controller, refreshSettings]);

  useEffect(() => { document.documentElement.dataset.theme = theme; }, [theme]);
  const toggleTheme = useCallback(() => {
    setTheme(t => { const next = t === "light" ? "dark" : "light"; safeSet("sp.theme", next); return next; });
  }, []);
  const dismiss = useCallback((id: number) => setToasts(state => ({ ...state, items: state.items.filter(t => t.id !== id) })), []);
  const toast = useCallback((item: Omit<Toast, "id">) => {
    const id = Date.now() + Math.random();
    setToasts(state => ({ epoch: auth.epoch, items: [...(state.epoch === auth.epoch ? state.items : []), { ...item, id }] }));
    setTimeout(() => dismiss(id), 4200);
  }, [auth.epoch, dismiss]);
  const refreshSession = useCallback(() => controller.revalidateIdentity(), [controller]);

  const value = useMemo<AppState>(() => ({
    isAdmin: auth.status === "authenticated" && auth.session?.user.role === "admin",
    userName: auth.session?.user.username ?? "",
    auth,
    signIn: (username, password) => controller.login(username, password),
    signOut: () => controller.logout(),
    changePassword: (current, next) => controller.changePassword(current, next),
    refreshSession,
    timezone: settingsState.epoch === auth.epoch ? settingsState.timezone : null, refreshSettings, readSettings,
    readLocal, invalidateLocal, focusRevision,
    displayTimezone: settingsState.epoch === auth.epoch ? settingsState.timezone : undefined,
    settingsRevision: settingsState.epoch === auth.epoch ? settingsState.revision : null,
    settingsSavedAt: settingsState.epoch === auth.epoch ? settingsState.savedAt : null,
    theme, toggleTheme,
    toasts: toastState.epoch === auth.epoch ? toastState.items : [], toast, dismiss,
    help,
  }), [auth, controller, refreshSession, settingsState, refreshSettings, readSettings, readLocal, invalidateLocal,
    focusRevision, theme, toggleTheme, toastState, toast, dismiss, help]);
  return <Ctx.Provider value={value}>{children}</Ctx.Provider>;
}

export function useApp() {
  const value = useContext(Ctx);
  if (!value) throw new Error("useApp outside provider");
  return value;
}

export function useFocusRefresh(reload: () => void) {
  const { focusRevision } = useApp();
  const seen = useRef(focusRevision);
  useEffect(() => {
    if (seen.current === focusRevision) return;
    seen.current = focusRevision;
    reload();
  }, [focusRevision, reload]);
}

// Arm after each completed read, so a slow request never races a periodic replacement.
export function useVisibleRead(result: unknown, delay = 5000) {
  const { focusRevision } = useApp();
  const [revision, setRevision] = useState(0);
  useEffect(() => {
    if (!result || document.visibilityState !== "visible") return;
    const timer = window.setTimeout(() => {
      if (document.visibilityState === "visible") setRevision(value => value + 1);
    }, delay);
    return () => window.clearTimeout(timer);
  }, [result, focusRevision, delay]);
  return `${focusRevision}:${revision}`;
}
