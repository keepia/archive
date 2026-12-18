import { lang, type Lang } from "./i18n";

// The texts of an account's content encryption on the Accounts pages
// (keepia/archive#111, part 3c of #51) and on a user's page of the Users
// page (keepia/archive#118). Only these lazy pages import this module, so
// it is not part of the initial bundle.
// The search notice of the mail view is in i18n.ts.

const messages = (n: string) => `${n} ${n === "1" ? "message" : "messages"}`;
const nachrichten = (n: string) => `${n} ${n === "1" ? "Nachricht" : "Nachrichten"}`;

const en = {
  title: "Encryption",
  tagOn: "Encrypted",
  tagEnabling: "Encrypting",
  tagDisabling: "Decrypting",
  /** The state of an account that is off, where a list shows it as text (a user's page). */
  tagOff: "Off",
  stateOff: "Off. Subjects, addresses and the text of this account's mail are stored readable in the database.",
  stateOn:
    "On. Subjects, addresses and the text of this account's mail are stored encrypted in the database. Search finds whole words and word beginnings, not parts of words.",
  stateEnabling: "Being switched on. New mail is stored encrypted; the archived mail is encrypted in the background.",
  stateDisabling: "Being switched off. New mail is stored readable; the archived mail is decrypted in the background.",
  stateReseal: "On. The archived mail is being encrypted again under a new key in the background.",
  /** The progress bar's label, by the run's direction. */
  progressOn: "Encrypting archived mail",
  progressOff: "Decrypting archived mail",
  progressReseal: "Encrypting again under the new key",
  progress: (done: string, total: string) => `${done} of ${messages(total)}`,
  /** Why the background work waits, with the messages it waits for. */
  waitingSeparation: (n: string) => `Waiting until the account has its own message storage (${messages(n)}).`,
  waitingSplit: (n: string) => `Waiting for the storage split of an upgrade to finish (${messages(n)}).`,
  waitingFile: (n: string) =>
    `${messages(n)} ${n === "1" ? "has" : "have"} a missing or damaged file; run verify on the command line. The work goes on once the files are restored.`,
  waitingDeferred: (n: string) => `${messages(n)} ${n === "1" ? "is" : "are"} busy with other background work; the work goes on by itself.`,
  switchOn: "Switch on…",
  switchOff: "Switch off…",
  groupStoreNote: "This account shares its customer group's message storage. An admin or the operator switches encryption on; the account then gets storage of its own first.",
  lockedNote: "Your customer group does not allow switching encryption off.",
  onTitle: (name: string) => `Switch on encryption for “${name}”?`,
  /** The heading for an admin switching on another user's account. */
  onTitleOf: (name: string, owner: string) => `Switch on encryption for “${name}” of “${owner}”?`,
  onText:
    "Subjects, addresses and the text of new and archived mail are then stored encrypted in the database; the archived mail is encrypted in the background.",
  onSearch:
    "Search in this account then finds whole words and word beginnings of 3 letters or more, not parts of words, and a phrase finds the messages that contain all its words.",
  onOld: "Backups and database logs from before keep the mail readable until they are deleted.",
  onSeparate:
    "The account first gets message storage of its own: copies of the messages it shares with other accounts of its group, counted against the group's quota.",
  onButton: "Switch on",
  offTitle: (name: string) => `Switch off encryption for “${name}”?`,
  offText:
    "Subjects, addresses and the text of this account's mail are then stored readable in the database again, for anyone with access to the database or its backups. Switching encryption on again later does not remove readable copies in backups made in between.",
  stepUp: "Confirm with your password",
  typeName: (name: string) => `Type ${name} to confirm`,
  offButton: "Switch off",
  atRestOff: "Encryption at rest is off on this server, and encrypting an account needs it. The operator turns it on.",
  ownerOnly: "Only the account's owner can switch encryption off.",
};

const de: typeof en = {
  title: "Verschlüsselung",
  tagOn: "Verschlüsselt",
  tagEnabling: "Wird verschlüsselt",
  tagDisabling: "Wird entschlüsselt",
  tagOff: "Aus",
  stateOff: "Aus. Betreff, Adressen und Text der Mail dieses Kontos liegen lesbar in der Datenbank.",
  stateOn:
    "An. Betreff, Adressen und Text der Mail dieses Kontos liegen verschlüsselt in der Datenbank. Die Suche findet ganze Wörter und Wortanfänge, keine Wortteile.",
  stateEnabling: "Wird eingeschaltet. Neue Mail wird verschlüsselt gespeichert; die archivierte Mail wird im Hintergrund verschlüsselt.",
  stateDisabling: "Wird ausgeschaltet. Neue Mail wird lesbar gespeichert; die archivierte Mail wird im Hintergrund entschlüsselt.",
  stateReseal: "An. Die archivierte Mail wird im Hintergrund unter einem neuen Schlüssel neu verschlüsselt.",
  progressOn: "Archivierte Mail wird verschlüsselt",
  progressOff: "Archivierte Mail wird entschlüsselt",
  progressReseal: "Neu verschlüsseln unter dem neuen Schlüssel",
  progress: (done, total) => `${done} von ${nachrichten(total)}`,
  waitingSeparation: (n) => `Wartet, bis das Konto einen eigenen Nachrichtenspeicher hat (${nachrichten(n)}).`,
  waitingSplit: (n) => `Wartet, bis die Speicheraufteilung eines Upgrades fertig ist (${nachrichten(n)}).`,
  waitingFile: (n) =>
    `${nachrichten(n)} ${n === "1" ? "hat" : "haben"} eine fehlende oder beschädigte Datei; führe verify auf der Kommandozeile aus. Die Arbeit geht weiter, sobald die Dateien wiederhergestellt sind.`,
  waitingDeferred: (n) => `${nachrichten(n)} ${n === "1" ? "ist" : "sind"} mit anderer Hintergrundarbeit beschäftigt; die Arbeit geht von selbst weiter.`,
  switchOn: "Einschalten…",
  switchOff: "Ausschalten…",
  groupStoreNote:
    "Dieses Konto teilt den Nachrichtenspeicher seiner Kundengruppe. Ein Admin oder der Betreiber schaltet die Verschlüsselung ein; das Konto bekommt dann zuerst einen eigenen Speicher.",
  lockedNote: "Deine Kundengruppe lässt das Ausschalten der Verschlüsselung nicht zu.",
  onTitle: (name) => `Verschlüsselung für „${name}“ einschalten?`,
  onTitleOf: (name, owner) => `Verschlüsselung für „${name}“ von „${owner}“ einschalten?`,
  onText:
    "Betreff, Adressen und Text neuer und archivierter Mail liegen dann verschlüsselt in der Datenbank; die archivierte Mail wird im Hintergrund verschlüsselt.",
  onSearch:
    "Die Suche in diesem Konto findet dann ganze Wörter und Wortanfänge ab 3 Buchstaben, keine Wortteile, und eine Wortgruppe findet die Nachrichten, die alle ihre Wörter enthalten.",
  onOld: "Sicherungen und Datenbank-Logs von vorher behalten die Mail lesbar, bis sie gelöscht werden.",
  onSeparate:
    "Das Konto bekommt zuerst einen eigenen Nachrichtenspeicher: Kopien der Nachrichten, die es mit anderen Konten seiner Gruppe teilt, angerechnet auf das Kontingent der Gruppe.",
  onButton: "Einschalten",
  offTitle: (name) => `Verschlüsselung für „${name}“ ausschalten?`,
  offText:
    "Betreff, Adressen und Text der Mail dieses Kontos liegen dann wieder lesbar in der Datenbank, für alle mit Zugriff auf die Datenbank oder ihre Sicherungen. Schaltest du die Verschlüsselung später wieder ein, bleiben lesbare Kopien in Sicherungen aus der Zwischenzeit erhalten.",
  stepUp: "Mit deinem Passwort bestätigen",
  typeName: (name) => `Gib ${name} zur Bestätigung ein`,
  offButton: "Ausschalten",
  atRestOff: "Auf diesem Server ist die Verschlüsselung der Nachrichtendateien aus, und die Verschlüsselung eines Kontos braucht sie. Der Betreiber schaltet sie ein.",
  ownerOnly: "Nur der Besitzer des Kontos kann die Verschlüsselung ausschalten.",
};

const dictionaries = { en, de } satisfies Record<Lang, typeof en>;

export type EncryptionText = typeof en;

/** The texts in the current UI language (the live lang binding of i18n.ts). */
export function encryptionText(): EncryptionText {
  return dictionaries[lang];
}

export function encryptionTextFor(l: Lang): EncryptionText {
  return dictionaries[l];
}
