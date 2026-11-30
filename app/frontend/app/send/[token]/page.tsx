"use client";

import { useCallback, useEffect, useState, useSyncExternalStore } from "react";
import { useRouteToken } from "@/hooks/useRouteToken";
import { useTranslations } from "next-intl";
import { linkAllowanceKey } from "@/lib/web-transfer-limit";
import { getSendInfo, getSendMeta, getSendChunk } from "@/lib/api";
import { Shield, Send, AlertTriangle, Clock } from "@/lib/icons";
import { openSendHash } from "@/lib/send-hash";
import { keyFromFragment } from "@/lib/share-link";
import { isSealed, keyFromBytes } from "@/lib/sealed";
import { resolveDownloadName, sniffFileType } from "@/lib/mime-sniff";
import { openLinkName } from "@/components/tokens/link-name";
import {
  ViewerCard,
  ViewerError,
  ViewerIncompleteLink,
  TokenFileHeader,
  useShortExpiry,
} from "@/components/tokens/viewer";
import {
  TokenPageShell,
  TokenActions,
  TokenInfoNote,
  TokenProgressStates,
} from "@/components/tokens/page-kit";
import { getPreviewType, getMimeType } from "@/components/tokens/preview-types";
import { downloadChunks } from "@/components/tokens/chunk-download";
import { useTokenViewer } from "@/components/tokens/use-token-viewer";
import type { DecryptContext, Progress } from "@/components/tokens/use-token-viewer";
import type { SendInfo } from "@/types";

const noopSubscribe = () => () => {};

export default function SendDownloadPage() {
  const t = useTranslations("tools");
  const formatExpiry = useShortExpiry();
  const token = useRouteToken();
  const [info, setInfo] = useState<SendInfo | null>(null);
  const encryptionKey = useSyncExternalStore(noopSubscribe, keyFromFragment, () => null);

  const decryptFile = useCallback(
    async (setProgress: (p: Progress) => void, { signal }: DecryptContext) => {
      if (!token || !encryptionKey) return null;

      const { deriveKeyBytes, decryptChunk, bytesToHex, createContentHasher, fromBase64 } =
        await import("@/lib/crypto");
      const { getDeviceProfile } = await import("@/lib/device-profile");
      const { getZstdCodec } = await import("@/lib/zstd");

      setProgress({ stage: t("pub.fetching"), percent: 0 });
      const meta = await getSendMeta(token, signal);

      setProgress({ stage: t("pub.deriving"), percent: 1 });
      const salt = fromBase64(meta.salt);
      const keyBytes = await deriveKeyBytes(encryptionKey, salt);
      const zstd = await getZstdCodec();

      const decryptedChunks = await downloadChunks({
        count: meta.chunk_count,
        concurrency: getDeviceProfile().maxConcurrentDownloads,
        setProgress,
        stageLabel: (done, total) => t("pub.decryptingN", { done, total }),
        signal,
        fetchChunk: async (index, chunkSignal) => {
          const res = await getSendChunk(token, index, chunkSignal);
          let plaintext: Uint8Array;
          try {
            plaintext = await decryptChunk(keyBytes, new Uint8Array(res.data));
          } catch {
            throw new Error(t("pub.decryptCorrupt"));
          }
          return res.compressed && zstd ? zstd.ZstdStream.decompress(plaintext) : plaintext;
        },
      });

      setProgress({ stage: t("pub.verifying"), percent: 93 });
      const hasher = await createContentHasher("plain");
      for (const c of decryptedChunks) hasher.update(c);
      const expectedHash = await openSendHash(meta.sha256, await keyFromBytes(keyBytes));
      if (bytesToHex(hasher.digest()) !== expectedHash) {
        throw new Error(t("pub.integrityMismatch"));
      }

      const head = decryptedChunks[0] ?? new Uint8Array();
      const originalName = resolveDownloadName(info?.file_name ?? "", head);
      const mime =
        getMimeType(originalName) || sniffFileType(head)?.mime || "application/octet-stream";
      return { blob: new Blob(decryptedChunks as BlobPart[], { type: mime }), originalName };
    },
    [token, encryptionKey, info, t],
  );

  const {
    pageState,
    setPageState,
    errorMsg,
    setErrorMsg,
    progress,
    previewUrl,
    fileName,
    handlePreview,
    handleDownload,
    handleSave,
    cancel,
  } = useTokenViewer({
    enabled: !!token && !!encryptionKey,
    decrypt: decryptFile,
    previewFallback: t("pub.decryptFailed"),
    downloadFallback: t("pub.downloadFailed"),
    fallbackSaveName: info?.file_name ?? "",
    onError: (err, fallbackMsg, { setPageState: setState, setErrorMsg: setMsg }) => {
      const allowance = linkAllowanceKey(err);
      setState("error");
      setMsg(allowance ? t(allowance) : err instanceof Error ? err.message : fallbackMsg);
    },
  });

  useEffect(() => {
    if (!token) return;
    getSendInfo(token)
      .then((data) => {
        setInfo(data);
        if (!data.valid) {
          setPageState("error");
          setErrorMsg(data.reason || t("pub.send.invalid"));
        } else {
          setPageState("ready");
        }
      })
      .catch(() => {
        setPageState("error");
        setErrorMsg(t("pub.send.notFound"));
      });
  }, [token, t, setPageState, setErrorMsg]);

  // The filename may be sealed under the link key (enc1:). Open it once both the
  // key (fragment) and the KDF salt (public, in the info response) are known.
  useEffect(() => {
    if (!info || !encryptionKey || !isSealed(info.file_name)) return;
    const sealed = info.file_name;
    const salt = info.salt;
    const apply = (name: string) =>
      setInfo((cur) => (cur && cur.file_name === sealed ? { ...cur, file_name: name } : cur));
    openLinkName(
      sealed,
      salt
        ? async () => {
            const { deriveKeyBytes, fromBase64 } = await import("@/lib/crypto");
            return keyFromBytes(await deriveKeyBytes(encryptionKey, fromBase64(salt)));
          }
        : null,
    )
      .then((name) => {
        if (name) return apply(name);
        // A sealed name that won't open means the key in the link is wrong.
        setPageState("error");
        setErrorMsg(t("token.wrongKey"));
      })
      .catch(() => {
        setPageState("error");
        setErrorMsg(t("token.wrongKey"));
      });
  }, [info, encryptionKey, t, setPageState, setErrorMsg]);

  // An unknown link's info has no file name.
  const previewType = info?.file_name ? getPreviewType(info.file_name) : "none";
  const noKey = pageState === "ready" && !encryptionKey;
  const namePending = !!info && !!encryptionKey && isSealed(info.file_name);

  return (
    <TokenPageShell
      icon={Send}
      brand="zcrypt Send"
      footer={t.rich("pub.send.footer", {
        b: (chunks) => <span className="font-semibold">{chunks}</span>,
      })}
    >
      <ViewerCard>
        {pageState === "error" && <ViewerError title={t("pub.unavailable")} message={errorMsg} />}

        {pageState === "ready" && info && noKey && <ViewerIncompleteLink />}

        {pageState === "ready" && info && !noKey && (
          <>
            <TokenFileHeader
              fileName={info.file_name}
              fileSize={info.file_size}
              previewType={previewType}
            />

            <div className="p-6 space-y-4">
              <div className="flex flex-wrap gap-2 text-[10px] text-[var(--color-text-muted)]">
                <span className="flex items-center gap-1 px-2 py-1 rounded-md bg-[var(--color-surface-1)]">
                  <Clock className="h-3 w-3" />
                  {t("shared.expiresIn", { when: formatExpiry(info.expires_at) })}
                </span>
                {info.burn_after_read && (
                  <span className="flex items-center gap-1 px-2 py-1 rounded-md bg-red-500/10 text-red-500">
                    <AlertTriangle className="h-3 w-3" />
                    {t("pub.send.burns")}
                  </span>
                )}
                <span className="flex items-center gap-1 px-2 py-1 rounded-md bg-[var(--color-surface-1)]">
                  <Shield className="h-3 w-3" />
                  {t("shared.e2e")}
                </span>
              </div>

              <TokenActions
                previewable={previewType !== "none"}
                disabled={namePending}
                onPreview={handlePreview}
                onDownload={handleDownload}
              />

              <TokenInfoNote>{t("pub.send.info")}</TokenInfoNote>
            </div>
          </>
        )}

        <TokenProgressStates
          pageState={pageState}
          loadingMessage={t("pub.loading")}
          info={info}
          progress={progress}
          fileName={fileName}
          previewType={previewType}
          previewUrl={previewUrl}
          onSave={handleSave}
          onCancel={cancel}
        />
      </ViewerCard>
    </TokenPageShell>
  );
}
