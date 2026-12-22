import { createElement, Fragment, type ReactNode } from "react";
import { localDay } from "./format";
import { lang, type Lang } from "./i18n";

// The texts of access by address (pklnx/archivum#128): the section on an
// own smtp (journal) account's page, the reader's rows in "Shared with
// you" and the section on a user's page. Only the Accounts and the Users
// chunks import this module, so it is not part of the initial bundle, as
// usersText.ts is not.

const en = {
  title: "Access by address",
  note: "These users can search, read and download the journal mail of their addresses: messages an address sent or received, Bcc included, within its period. They do not see envelopes and cannot change the account. Their reads are in your Log.",
  coverage:
    "An address covers the mail whose envelope names it. Mail to a distribution list names its members only if the mail server lists them: Exchange does, Postfix depends on where it makes the copy. Otherwise give the list's address to its members.",
  none: "No one has access by address.",
  removedNote: "A removed account gives no new access; existing access can still be shortened or removed.",
  colUser: "User",
  colAddress: "Address",
  colPeriod: "Period",
  periodOpen: (from: string) => `from ${from}`,
  periodRange: (from: string, to: string) => `${from} to ${to}`,
  address: "Address",
  from: "Received from",
  until: "Received until",
  fromHelp: "Mail the archive received on or after this day (days in UTC). For someone who takes over an address, use their own start.",
  untilHelp: "Optional; this day is included. Leave it empty while the address belongs to this person.",
  add: "Add",
  sharedTag: "Shared address",
  sharedHint: (n: number) => `${n} users have this address. Each sees all of its mail in their period.`,
  overlapWarning: "Someone else has this address in an overlapping period. Both see all of its mail.",
  added: (user: string, address: string) => `${user} can now read the mail of ${address}.`,
  changed: "Period saved.",
  removed: (user: string, address: string) => `${user} can no longer read the mail of ${address}.`,
  editLabel: (user: string, address: string) => `Edit: period of ${address} for ${user}`,
  removeLabel: (user: string, address: string) => `Remove: ${address} from ${user}`,
  errSelf: "You already see this account's mail.",
  errAuditor: "Auditors cannot get access by address.",
  errAddress: "Enter one address, such as anna@example.com.",
  errReceiving: "The journal copies are delivered to this address; it cannot be given.",
  errFrom: "Enter the first day.",
  errPeriod: "The last day must not be before the first.",
  errOverlap: "This user already has this address in that period.",
  errLimit: "Too many addresses: at most 100 per user and 10,000 per account.",
  errNotSmtp: "Access by address exists only for smtp (journal) accounts.",
  errRemoved: "This account is removed and gives no new access.",
  errWiden: "On a removed account a period can only be shortened.",
  errChanged: "The account changed in the meantime. Reload the page and try again.",
  waiting: (n: string) => `Older journal mail becomes visible by address once the archive has indexed its envelopes (${n} left).`,
  accessColumn: "Access",
  wholeAccount: "Whole account",
  byAddress: "By address",
  readerNote:
    "You read the journal mail of your addresses here: messages they sent or received, Bcc included, within their periods. The account's owner sees your reads in their Log.",
  yourAddresses: "Your addresses",
  othersToo: "Others have this address too and see the same mail.",
  adminNote: "Given by the owner of the journal account. You can remove this access; only the owner can give it.",
  adminNone: "No access by address.",
};

const de: typeof en = {
  title: "Zugriff über Adressen",
  note: "Diese Benutzer können die Journal-Mails ihrer Adressen suchen, lesen und herunterladen: Nachrichten, die eine Adresse gesendet oder empfangen hat, auch als Bcc, innerhalb ihres Zeitraums. Umschläge sehen sie nicht, und das Konto ändern können sie nicht. Ihre Zugriffe stehen in deinem Protokoll.",
  coverage:
    "Eine Adresse umfasst die Mails, in deren Umschlag sie steht. Mails an einen Verteiler nennen seine Mitglieder nur, wenn der Mailserver sie aufführt: Exchange tut das, bei Postfix hängt es davon ab, wo die Kopie entsteht. Sonst gib die Adresse des Verteilers seinen Mitgliedern.",
  none: "Niemand hat Zugriff über Adressen.",
  removedNote: "Ein entferntes Konto gibt keinen neuen Zugriff; bestehender lässt sich noch verkürzen oder entfernen.",
  colUser: "Benutzer",
  colAddress: "Adresse",
  colPeriod: "Zeitraum",
  periodOpen: (from) => `ab ${from}`,
  periodRange: (from, to) => `${from} bis ${to}`,
  address: "Adresse",
  from: "Empfangen ab",
  until: "Empfangen bis",
  fromHelp: "Mails, die das Archiv an oder nach diesem Tag empfangen hat (Tage in UTC). Wer eine Adresse übernimmt, bekommt das eigene Anfangsdatum.",
  untilHelp: "Optional; dieser Tag zählt mit. Leer lassen, solange die Adresse zu dieser Person gehört.",
  add: "Hinzufügen",
  sharedTag: "Geteilte Adresse",
  sharedHint: (n) => `${n} Benutzer haben diese Adresse. Alle sehen sämtliche Mails der Adresse, jeweils in ihrem Zeitraum.`,
  overlapWarning: "Jemand anderes hat diese Adresse in einem überlappenden Zeitraum. Beide sehen alle ihre Mails.",
  added: (user, address) => `${user} kann jetzt die Mails von ${address} lesen.`,
  changed: "Zeitraum gespeichert.",
  removed: (user, address) => `${user} kann die Mails von ${address} nicht mehr lesen.`,
  editLabel: (user, address) => `Bearbeiten: Zeitraum von ${address} für ${user}`,
  removeLabel: (user, address) => `Entfernen: ${address} von ${user}`,
  errSelf: "Die Mails dieses Kontos siehst du schon.",
  errAuditor: "Prüfer können keinen Zugriff über Adressen bekommen.",
  errAddress: "Gib eine Adresse ein, etwa anna@example.com.",
  errReceiving: "An diese Adresse gehen die Journal-Kopien; sie kann nicht vergeben werden.",
  errFrom: "Gib den ersten Tag ein.",
  errPeriod: "Der letzte Tag darf nicht vor dem ersten liegen.",
  errOverlap: "Dieser Benutzer hat diese Adresse in dem Zeitraum schon.",
  errLimit: "Zu viele Adressen: höchstens 100 pro Benutzer und 10.000 pro Konto.",
  errNotSmtp: "Zugriff über Adressen gibt es nur für smtp-Konten (Journal).",
  errRemoved: "Dieses Konto ist entfernt und gibt keinen neuen Zugriff.",
  errWiden: "Bei einem entfernten Konto lässt sich ein Zeitraum nur verkürzen.",
  errChanged: "Das Konto wurde inzwischen geändert. Lade die Seite neu und versuche es noch einmal.",
  waiting: (n) => `Ältere Journal-Mails werden über Adressen sichtbar, sobald das Archiv ihre Umschläge erfasst hat (noch ${n}).`,
  accessColumn: "Zugriff",
  wholeAccount: "Ganzes Konto",
  byAddress: "Über Adressen",
  readerNote:
    "Hier liest du die Journal-Mails deiner Adressen: Nachrichten, die sie gesendet oder empfangen haben, auch als Bcc, im jeweiligen Zeitraum. Der Besitzer des Kontos sieht deine Zugriffe in seinem Protokoll.",
  yourAddresses: "Deine Adressen",
  othersToo: "Andere haben diese Adresse auch und sehen dieselben Mails.",
  adminNote: "Vergeben vom Besitzer des Journal-Kontos. Du kannst diesen Zugriff entfernen; vergeben kann ihn nur der Besitzer.",
  adminNone: "Kein Zugriff über Adressen.",
};

const dictionaries = { en, de } satisfies Record<Lang, typeof en>;

export type AddressText = typeof en;

/** The texts in the current UI language (the live lang binding of i18n.ts). */
export function addressText(): AddressText {
  return dictionaries[lang];
}

export function addressTextFor(l: Lang): AddressText {
  return dictionaries[l];
}

/** A period in the user's date format: "from 1 Mar 2026" or "1 Mar 2026 to 31 Mar 2026". */
export function periodText(from: string, until: string | null): string {
  const a = addressText();
  return until ? a.periodRange(localDay(from), localDay(until)) : a.periodOpen(localDay(from));
}

/**
 * An address or account name that a narrow column breaks after "@" and "/"
 * and before ".", not inside a word (an optional break, <wbr>, at each).
 */
export function breakable(text: string): ReactNode {
  return text.split(/(?<=[@/])|(?=\.)/).map((part, i) => createElement(Fragment, { key: i }, i > 0 ? createElement("wbr") : null, part));
}
