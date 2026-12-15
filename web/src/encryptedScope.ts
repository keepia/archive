import type { AccountsResponse } from "./api";

/**
 * Whether the mail view's scope holds an account whose content is encrypted
 * or being switched (keepia/archive#111): its search finds words and word
 * beginnings, not parts of words, and the search area says so. account is
 * the account= of the URL: an own account's name, or owner/name for one
 * shared with the user; empty for all of them. An auditor's list carries no
 * encryption state, so it never counts.
 */
export function encryptedInScope(data: Pick<AccountsResponse, "accounts" | "shared"> | null, account: string): boolean {
  if (!data) return false;
  const encrypted = (e: string | undefined) => e !== undefined && e !== "off";
  if (account === "") return data.accounts.some((a) => encrypted(a.encryption)) || data.shared.some((a) => encrypted(a.encryption));
  return data.accounts.some((a) => a.name === account && encrypted(a.encryption)) || data.shared.some((a) => a.key === account && encrypted(a.encryption));
}
