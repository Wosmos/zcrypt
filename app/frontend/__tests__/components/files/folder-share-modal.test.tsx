import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClientProvider } from "@tanstack/react-query";
import { queryClient } from "@/lib/query-client";
import type { DecryptedFolder } from "@/hooks/useFolders";
import type { FileMetadata } from "@/types";

const createFolderShareLink = vi.hoisted(() => vi.fn());
vi.mock("@/lib/folder-share", () => ({ createFolderShareLink, warmFolderShareKeys: vi.fn() }));
vi.mock("@/lib/folder-tree", () => ({
  collectSubtreeFolderIds: vi.fn(async () => new Set(["dir"])),
}));
vi.mock("@/lib/api", async (original) => ({
  ...(await original<typeof import("@/lib/api")>()),
  listFolderShares: vi.fn(async () => []),
}));

import { FolderShareModal } from "@/components/files/folder-share-modal";

const folder = { id: "dir", name: "Photos" } as DecryptedFolder;
const files = ["a", "b"].map((id) => ({ id, folder_id: "dir" }) as FileMetadata);

describe("folder share dialog", () => {
  beforeEach(() => {
    createFolderShareLink.mockResolvedValue({ url: "https://x/f/t#key=k", shared: 2, skipped: 0 });
  });

  it("asks for 20 full downloads of the folder, counted per file", async () => {
    render(
      <QueryClientProvider client={queryClient}>
        <FolderShareModal folder={folder} open onOpenChange={() => {}} files={files} />
      </QueryClientProvider>,
    );
    const button = await screen.findByRole("button", { name: /create|generate/i });
    await waitFor(() => expect(button).toBeEnabled());
    fireEvent.click(button);
    await waitFor(() => expect(createFolderShareLink).toHaveBeenCalled());
    expect(createFolderShareLink.mock.calls[0][3]).toMatchObject({ maxDownloads: 40 });
  });
});
