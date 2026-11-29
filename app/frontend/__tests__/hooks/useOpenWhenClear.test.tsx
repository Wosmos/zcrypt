import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { renderHook } from "@testing-library/react";

const tour = vi.hoisted(() => ({ active: false }));
vi.mock("@/components/onboarding/tour-provider", () => ({
  useTour: () => ({ isActive: () => tour.active }),
}));

import { useOpenWhenClear } from "@/hooks/useOpenWhenClear";
import { useWhatsNewStore } from "@/store/whats-new";

beforeEach(() => {
  vi.useFakeTimers();
  tour.active = false;
  useWhatsNewStore.setState({ open: false });
});

afterEach(() => {
  vi.useRealTimers();
});

describe("useOpenWhenClear", () => {
  it("opens after the first delay when nothing is in the way", () => {
    const open = vi.fn();
    renderHook(() => useOpenWhenClear(true, open));
    vi.advanceTimersByTime(2499);
    expect(open).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it("never opens when it is not wanted", () => {
    const open = vi.fn();
    renderHook(() => useOpenWhenClear(false, open));
    vi.advanceTimersByTime(60_000);
    expect(open).not.toHaveBeenCalled();
  });

  it("waits while the tour is running, then opens", () => {
    tour.active = true;
    const open = vi.fn();
    renderHook(() => useOpenWhenClear(true, open));
    vi.advanceTimersByTime(2500 + 1500 * 3);
    expect(open).not.toHaveBeenCalled();
    tour.active = false;
    vi.advanceTimersByTime(1500);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it("waits while the What's new dialog is open, then opens", () => {
    useWhatsNewStore.setState({ open: true });
    const open = vi.fn();
    renderHook(() => useOpenWhenClear(true, open));
    vi.advanceTimersByTime(2500 + 1500);
    expect(open).not.toHaveBeenCalled();
    useWhatsNewStore.setState({ open: false });
    vi.advanceTimersByTime(1500);
    expect(open).toHaveBeenCalledTimes(1);
  });

  it("calls the latest callback, and stops when unmounted or no longer wanted", () => {
    const first = vi.fn();
    const second = vi.fn();
    const { rerender, unmount } = renderHook(
      ({ wanted, open }: { wanted: boolean; open: () => void }) => useOpenWhenClear(wanted, open),
      { initialProps: { wanted: true, open: first } },
    );
    rerender({ wanted: true, open: second });
    vi.advanceTimersByTime(2500);
    expect(first).not.toHaveBeenCalled();
    expect(second).toHaveBeenCalledTimes(1);

    const third = vi.fn();
    rerender({ wanted: false, open: third });
    rerender({ wanted: true, open: third });
    unmount();
    vi.advanceTimersByTime(60_000);
    expect(third).not.toHaveBeenCalled();
  });
});
