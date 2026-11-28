"use client";

import { useEffect, useRef, useState, useSyncExternalStore } from "react";
import { createHelpClient } from "@sub-pool/contracts/client";
import { HelpController, initialHelp } from "./help-data";
import type { AuthSnapshot, SessionController } from "./session";

export function useHelpData(auth: AuthSnapshot, session: SessionController, focusRevision: number) {
  const [controller] = useState(() => new HelpController(
    () => createHelpClient(window.location.origin), session.getSnapshot, () => session.revalidateIdentity(),
  ));
  const state = useSyncExternalStore(controller.subscribe, controller.getSnapshot, () => initialHelp);
  useEffect(() => {
    controller.reset();
    if (auth.status === "authenticated") void controller.load();
    return () => controller.dispose();
  }, [controller, auth.status, auth.epoch]);
  const seenFocus = useRef(focusRevision);
  useEffect(() => {
    if (seenFocus.current === focusRevision) return;
    seenFocus.current = focusRevision;
    void controller.load();
  }, [controller, focusRevision]);
  return { ...state, load: controller.load, markRead: controller.markRead };
}
