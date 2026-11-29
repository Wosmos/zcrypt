"use client";

import { useEffect, useRef } from "react";
import { useTour } from "@/components/onboarding/tour-provider";
import { useWhatsNewStore } from "@/store/whats-new";

const FIRST_DELAY_MS = 2500;
const RETRY_MS = 1500;

/** Runs `open` once the tour and the What's new dialog are out of the way. */
export function useOpenWhenClear(wanted: boolean, open: () => void) {
  const { isActive } = useTour();
  const openRef = useRef(open);
  useEffect(() => {
    openRef.current = open;
  });
  useEffect(() => {
    if (!wanted) return;
    let timer: ReturnType<typeof setTimeout>;
    const attempt = () => {
      if (isActive() || useWhatsNewStore.getState().open) {
        timer = setTimeout(attempt, RETRY_MS);
        return;
      }
      openRef.current();
    };
    timer = setTimeout(attempt, FIRST_DELAY_MS);
    return () => clearTimeout(timer);
  }, [wanted, isActive]);
}
