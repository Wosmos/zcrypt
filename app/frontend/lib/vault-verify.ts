import { getFileMeta } from "@/lib/api";
import { ensureFiles } from "@/store/files";
import { resolveFileKey, fromBase64, IncorrectPassphraseError } from "@/lib/crypto";
import { useFolderRegistry } from "@/store/folder-registry";
import { isMk1, verifyPassphraseAgainstMasterKey } from "@/lib/master-key";

/**
 * Verify a typed vault passphrase WITHOUT a stored verifier, by reusing an
 * existing file's envelope as the test: derive the KEK from the passphrase + that
 * file's salt and try to unwrap its `wrapped_cek`. A wrong passphrase derives the
 * wrong KEK, so AES-GCM authentication fails (surfaced as IncorrectPassphraseError)
 *: exactly the same check `resolveFileKey` already does at decrypt time, just run
 * up front so the unlock modal can reject a bad passphrase instead of caching it.
 *
 * Returns:
 *  - `false` → the passphrase is DEFINITIVELY wrong (a real file's CEK won't unwrap).
 *  - `true`  → verified correct, OR the check is inconclusive (empty vault, only
 *              legacy non-envelope files, or a transient API error). We never block
 *              unlocking on an inconclusive result: a genuinely wrong passphrase
 *              still fails later at decrypt time, so the worst case is the previous
 *              behavior, never a false "wrong passphrase".
 *
 * Zero-knowledge: the passphrase never leaves the device; this only reads file
 * metadata the client already fetches in order to decrypt.
 */
export async function verifyVaultPassphrase(passphrase: string): Promise<boolean> {
  // The wrapped account master key is a verifier that does not depend on any
  // file: unwrapping it proves the passphrase even for an empty vault.
  const viaMasterKey = await verifyPassphraseAgainstMasterKey(passphrase);
  if (viaMasterKey === true) return true;

  const viaFiles = await probeFiles(passphrase);
  if (viaMasterKey === null) return viaFiles !== "wrong";
  // MK rejected it. A file that still opens means the account keys were wrapped
  // under another passphrase than the files: the files win.
  if (viaFiles === "ok") {
    console.warn("vault unlock: passphrase opens files but not the account master key");
    return true;
  }
  return false;
}

type Probe = "ok" | "wrong" | "unknown";

// Unwrap-tests a few files. One success is proof. A rejection is proof only for
// a file known to sit outside a password-protected folder (such a file rejects
// the vault passphrase without it being wrong), so each PBKDF2 derivation past
// the first is paid only for files whose folder protection is unknown.
async function probeFiles(passphrase: string): Promise<Probe> {
  let files;
  try {
    files = await ensureFiles();
  } catch {
    return "unknown";
  }
  if (!files?.length) return "unknown";

  const registry = useFolderRegistry.getState();
  const candidates = files
    .filter((f) => !f.folder_id || !registry.isProtected(f.folder_id))
    .sort((a, b) => Number(!!a.folder_id) - Number(!!b.folder_id))
    .slice(0, 5);
  const conclusive = (folderId: string | null | undefined) =>
    !folderId || registry.get(folderId) != null;
  const metas = await Promise.all(candidates.map((file) => getFileMeta(file.id).catch(() => null)));
  let rejected = false;
  for (const [i, meta] of metas.entries()) {
    if (!meta?.wrapped_cek) continue;
    if (isMk1(meta.wrapped_cek)) continue; // checked through the master key above
    try {
      await resolveFileKey(passphrase, fromBase64(meta.salt), meta.wrapped_cek);
      return "ok";
    } catch (err) {
      if (!(err instanceof IncorrectPassphraseError)) continue; // odd file, try the next
      if (conclusive(candidates[i].folder_id)) return "wrong";
      rejected = true;
    }
  }
  return rejected ? "wrong" : "unknown";
}
