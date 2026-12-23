import { lang, type Lang } from "./i18n";

// The texts of customer groups on the Users page (#470 part 2). Only
// UsersPage imports this module, so it is part of the lazy Users chunk and
// not of the initial bundle, as settingsText.ts is for the settings pages.

const sharesEnded = (n: number) => (n === 0 ? "No shares ended." : n === 1 ? "1 share ended." : `${n} shares ended.`);
const grantsEnded = (n: number) => (n === 0 ? "" : n === 1 ? " 1 auditor grant ended." : ` ${n} auditor grants ended.`);
/** Entries of access by address (pklnx/archivum#128) a group change ended. */
const accessEnded = (n: number) => (n === 0 ? "" : n === 1 ? " Access by address ended: 1 entry." : ` Access by address ended: ${n} entries.`);
/** The grants a removal ended, as "“Audit 2023” (pat), …". */
const grantList = (grants: { label: string; owner: string }[]) => grants.map((g) => `“${g.label}” (${g.owner})`).join(", ");

const en = {
  colGroup: "Group",
  allGroups: "All groups",
  chooseGroup: "Choose a group",
  groupRequired: "Choose a group.",
  changeGroup: "Change group",
  changeGroupTitle: (user: string) => `Change the group of “${user}”`,
  newGroup: "New group",
  changeGroupText: (user: string, group: string, auditor = false) =>
    `Shares, auditor grants and access by address between ${user} and users of ${group} end.${auditor ? "" : ` The accounts ${user} owns move along.`}`,
  groupChanged: (user: string, group: string, n: number, grants = 0, access = 0) =>
    `${user} is now in ${group}. ${sharesEnded(n)}${grantsEnded(grants)}${accessEnded(access)}`,
  // Separate storage before a group change (#35, part 3).
  separateStorage: "Separate storage",
  separateTitle: "Separate the storage first",
  separateText: (user: string) =>
    `The accounts ${user} owns share their group's message storage. A background job gives each of them its own copies of its messages; then the group can be changed. No message is deleted.`,
  separating: "Separating storage…",
  separationProgress: (examined: string, done: string) => `${examined} messages examined, ${done} moved or copied.`,
  separatedTitle: "Storage separated",
  separatedText: "The group can be changed now.",
  splitPendingTitle: "The storage split is not finished",
  splitPendingText: (user: string) =>
    `Messages of ${user} stored before the upgrade are still shared with other groups. Change the group once the storage split has finished; the command line's status shows its progress.`,
  // Auditor logins (#393 part 3).
  role: "Role",
  roleMember: "User",
  roleAdmin: "Admin",
  roleAuditor: "Auditor",
  roleAuditorTag: "auditor",
  auditorHelp:
    "An auditor reads only what owners of its group grant it, for a limited time and read-only. It must set up two-factor authentication at first sign-in and never owns accounts. Give a tax advisor one login per customer group.",
  removeAuditorText: (user: string) => `The auditor grants of ${user} end at once; they stay in the owners' lists as history.`,
  auditorRemoved: (user: string, grants: { label: string; owner: string }[]) =>
    grants.length === 0 ? `${user} is removed.` : `${user} is removed. Auditor grants ended: ${grantList(grants)}.`,
  groupsTitle: "Groups",
  groupsHelp:
    "Every user belongs to one customer group, every account to its owner's. Users share accounts only within their group and never see other groups' users.",
  addGroup: "Add group",
  groupName: "Group name",
  groupNameRequired: "Enter a name.",
  colUsers: "Users",
  groupActions: (group: string) => `Actions for group ${group}`,
  renameGroup: "Rename",
  renameGroupTitle: (group: string) => `Rename “${group}”`,
  removeGroup: "Remove",
  removeGroupTitle: (group: string) => `Remove “${group}”?`,
  removeGroupText: "The group has no users. This cannot be undone.",
  groupHasUsers: "Groups with users cannot be removed; move them to another group first.",
  colQuota: "Storage quota",
  noQuota: "None",
  quotaHelp: "Quotas are set on the Storage page.",
  colDeduplicate: "Deduplication",
  deduplicateOn: "On",
  deduplicateOff: "Off",
  deduplicateWaiting: "Waiting for a choice",
  deduplicateHelp: "With deduplication, the accounts of a group share one copy of a message they all archived.",
  waitingHelp:
    "Groups that had accounts before deduplication was a setting keep sharing copies within the group until the operator chooses for them on the command line.",
  deduplicateLabel: "Deduplicate messages within the group",
  deduplicateFixed:
    "The group's accounts share one copy of a message they all archived. This cannot be changed once the first account belongs to the group.",
  // Content encryption of a group's accounts (pklnx/archivum#111).
  colEncryptionDefault: "New accounts",
  colEncryptionLock: "Switching encryption off",
  encryptionDefaultOn: "Encrypted",
  encryptionDefaultOff: "Not encrypted",
  encryptionLocked: "Locked",
  encryptionAllowed: "Allowed",
  // Offline copies on devices (pklnx/archivum#247).
  colOfflineCopies: "Offline copies of encrypted accounts",
  offlineAllowed: "Allowed",
  offlineBlocked: "Not allowed",
  noOfflineCopiesLabel: "No offline copies",
  noOfflineCopiesHelp:
    "Apps on a device cannot keep a copy of the group's encrypted accounts. Copies that exist are deleted at the device's next check. Reading online stays possible.",
  encryptionHelp:
    "New accounts of a group start encrypted when its default says so; a lock keeps owners from switching encryption off for the group's accounts. A group can also rule out offline copies of its encrypted accounts.",
  groupEncryption: "Encryption…",
  groupEncryptionTitle: (group: string) => `Encryption of “${group}”`,
  encryptionDefaultLabel: "Encrypt new accounts",
  encryptionDefaultHelp:
    "Accounts created from now on start encrypted and get message storage of their own. Existing accounts keep their setting. Needs encryption at rest on the server.",
  encryptionLockLabel: "Do not allow switching encryption off",
  encryptionLockHelp:
    "Owners, and the operator on the command line, cannot switch an account of the group off. The lock switches no account on, and a switch-off already running finishes.",
  encryptionAtRestOff: "Encryption at rest is off on this server, and the encryption default needs it. The operator turns it on.",
  // With one group the Users page shows no groups (#470): an Encryption
  // section and a dialog without the group (pklnx/archivum#118).
  encryptionHelpSingle: "New accounts start encrypted when the default says so; a lock keeps owners from switching encryption off. Offline copies of encrypted accounts can be ruled out too.",
  encryptionSingleTitle: "Encryption settings",
  encryptionLockHelpSingle:
    "Owners, and the operator on the command line, cannot switch encryption off for any account. The lock switches no account on, and a switch-off already running finishes.",
  noOfflineCopiesHelpSingle:
    "Apps on a device cannot keep a copy of encrypted accounts. Copies that exist are deleted at the device's next check. Reading online stays possible.",
  // The Accounts section of a user's page (pklnx/archivum#118).
  accountsHelp: "The accounts this user owns. You can switch encryption on for them; only the owner can switch it off.",
};

const de: typeof en = {
  colGroup: "Gruppe",
  allGroups: "Alle Gruppen",
  chooseGroup: "Gruppe wählen",
  groupRequired: "Wähle eine Gruppe.",
  changeGroup: "Gruppe ändern",
  changeGroupTitle: (user) => `Gruppe von „${user}“ ändern`,
  newGroup: "Neue Gruppe",
  changeGroupText: (user, group, auditor = false) =>
    `Freigaben, Prüferzugänge und Zugriffe über Adressen zwischen ${user} und Benutzern von ${group} enden.${auditor ? "" : ` Die Konten von ${user} ziehen mit um.`}`,
  groupChanged: (user, group, n, grants = 0, access = 0) =>
    `${user} ist jetzt in ${group}. ${n === 0 ? "Keine Freigabe endete." : n === 1 ? "1 Freigabe endete." : `${n} Freigaben endeten.`}${
      grants === 0 ? "" : grants === 1 ? " 1 Prüferzugang endete." : ` ${grants} Prüferzugänge endeten.`
    }${access === 0 ? "" : access === 1 ? " Zugriff über Adressen beendet: 1 Eintrag." : ` Zugriff über Adressen beendet: ${access} Einträge.`}`,
  separateStorage: "Speicher trennen",
  separateTitle: "Zuerst den Speicher trennen",
  separateText: (user) =>
    `Die Konten von ${user} teilen den Nachrichtenspeicher ihrer Gruppe. Ein Hintergrundjob gibt jedem von ihnen eigene Kopien seiner Nachrichten; danach kann die Gruppe geändert werden. Keine Nachricht wird gelöscht.`,
  separating: "Speicher wird getrennt…",
  separationProgress: (examined, done) => `${examined} Nachrichten geprüft, ${done} verschoben oder kopiert.`,
  separatedTitle: "Speicher getrennt",
  separatedText: "Die Gruppe kann jetzt geändert werden.",
  splitPendingTitle: "Die Speicheraufteilung ist nicht fertig",
  splitPendingText: (user) =>
    `Nachrichten von ${user} aus der Zeit vor dem Upgrade sind noch mit anderen Gruppen geteilt. Ändere die Gruppe, sobald die Speicheraufteilung fertig ist; der Status auf der Kommandozeile zeigt den Fortschritt.`,
  role: "Rolle",
  roleMember: "Benutzer",
  roleAdmin: "Admin",
  roleAuditor: "Prüfer",
  roleAuditorTag: "Prüfer",
  auditorHelp:
    "Ein Prüfer liest nur, was ihm Besitzer seiner Gruppe freigeben, befristet und nur lesend. Er muss bei der ersten Anmeldung die Zwei-Faktor-Authentifizierung einrichten und besitzt nie Konten. Eine Steuerberatung bekommt eine Anmeldung je Kundengruppe.",
  removeAuditorText: (user) => `Die Prüferzugänge von ${user} enden sofort; sie bleiben als Verlauf in den Listen der Besitzer.`,
  auditorRemoved: (user, grants) =>
    grants.length === 0
      ? `${user} ist entfernt.`
      : `${user} ist entfernt. Beendete Prüferzugänge: ${grants.map((g) => `„${g.label}“ (${g.owner})`).join(", ")}.`,
  groupsTitle: "Gruppen",
  groupsHelp:
    "Jeder Benutzer gehört zu einer Kundengruppe, jedes Konto zu der seines Besitzers. Benutzer teilen Konten nur innerhalb ihrer Gruppe und sehen nie Benutzer anderer Gruppen.",
  addGroup: "Gruppe hinzufügen",
  groupName: "Gruppenname",
  groupNameRequired: "Gib einen Namen ein.",
  colUsers: "Benutzer",
  groupActions: (group) => `Aktionen für Gruppe ${group}`,
  renameGroup: "Umbenennen",
  renameGroupTitle: (group) => `„${group}“ umbenennen`,
  removeGroup: "Entfernen",
  removeGroupTitle: (group) => `„${group}“ entfernen?`,
  removeGroupText: "Die Gruppe hat keine Benutzer. Das lässt sich nicht rückgängig machen.",
  groupHasUsers: "Gruppen mit Benutzern lassen sich nicht entfernen; verschiebe sie zuerst in eine andere Gruppe.",
  colQuota: "Speicherkontingent",
  noQuota: "Keins",
  quotaHelp: "Kontingente werden auf der Seite Speicher festgelegt.",
  colDeduplicate: "Deduplizierung",
  deduplicateOn: "An",
  deduplicateOff: "Aus",
  deduplicateWaiting: "Wartet auf Auswahl",
  deduplicateHelp: "Mit Deduplizierung teilen sich die Konten einer Gruppe eine Kopie einer Nachricht, die sie alle archiviert haben.",
  waitingHelp:
    "Gruppen, die schon Konten hatten, bevor Deduplizierung eine Einstellung war, teilen Kopien innerhalb der Gruppe, bis der Betreiber auf der Kommandozeile für sie wählt.",
  deduplicateLabel: "Nachrichten innerhalb der Gruppe deduplizieren",
  deduplicateFixed:
    "Die Konten der Gruppe teilen sich eine Kopie einer Nachricht, die sie alle archiviert haben. Das lässt sich nicht mehr ändern, sobald das erste Konto zur Gruppe gehört.",
  colEncryptionDefault: "Neue Konten",
  colEncryptionLock: "Ausschalten der Verschlüsselung",
  encryptionDefaultOn: "Verschlüsselt",
  encryptionDefaultOff: "Nicht verschlüsselt",
  encryptionLocked: "Gesperrt",
  encryptionAllowed: "Erlaubt",
  colOfflineCopies: "Offline-Kopien verschlüsselter Konten",
  offlineAllowed: "Erlaubt",
  offlineBlocked: "Nicht erlaubt",
  noOfflineCopiesLabel: "Keine Offline-Kopien",
  noOfflineCopiesHelp:
    "Apps auf einem Gerät können keine Kopie der verschlüsselten Konten dieser Gruppe speichern. Vorhandene Kopien werden bei der nächsten Prüfung des Geräts gelöscht. Online lesen bleibt möglich.",
  encryptionHelp:
    "Neue Konten einer Gruppe starten verschlüsselt, wenn ihre Vorgabe das sagt; eine Sperre hindert Besitzer daran, die Verschlüsselung für Konten der Gruppe auszuschalten. Eine Gruppe kann auch Offline-Kopien ihrer verschlüsselten Konten ausschließen.",
  groupEncryption: "Verschlüsselung…",
  groupEncryptionTitle: (group) => `Verschlüsselung von „${group}“`,
  encryptionDefaultLabel: "Neue Konten verschlüsseln",
  encryptionDefaultHelp:
    "Ab jetzt angelegte Konten starten verschlüsselt und bekommen einen eigenen Nachrichtenspeicher. Bestehende Konten behalten ihre Einstellung. Braucht die Verschlüsselung der Nachrichtendateien auf dem Server.",
  encryptionLockLabel: "Ausschalten der Verschlüsselung nicht erlauben",
  encryptionLockHelp:
    "Besitzer und der Betreiber auf der Kommandozeile können die Verschlüsselung eines Kontos der Gruppe nicht ausschalten. Die Sperre schaltet kein Konto ein, und ein bereits laufendes Ausschalten läuft zu Ende.",
  encryptionAtRestOff: "Auf diesem Server ist die Verschlüsselung der Nachrichtendateien aus, und die Vorgabe braucht sie. Der Betreiber schaltet sie ein.",
  encryptionHelpSingle:
    "Neue Konten starten verschlüsselt, wenn die Vorgabe das sagt; eine Sperre hindert Besitzer daran, die Verschlüsselung auszuschalten. Auch Offline-Kopien verschlüsselter Konten lassen sich ausschließen.",
  encryptionSingleTitle: "Einstellungen zur Verschlüsselung",
  encryptionLockHelpSingle:
    "Besitzer und der Betreiber auf der Kommandozeile können die Verschlüsselung keines Kontos ausschalten. Die Sperre schaltet kein Konto ein, und ein bereits laufendes Ausschalten läuft zu Ende.",
  noOfflineCopiesHelpSingle:
    "Apps auf einem Gerät können keine Kopie verschlüsselter Konten speichern. Vorhandene Kopien werden bei der nächsten Prüfung des Geräts gelöscht. Online lesen bleibt möglich.",
  accountsHelp: "Die Konten, die dieser Benutzer besitzt. Du kannst für sie die Verschlüsselung einschalten; ausschalten kann sie nur der Besitzer.",
};

const dictionaries = { en, de } satisfies Record<Lang, typeof en>;

export type UsersText = typeof en;

/** The texts in the current UI language (the live lang binding of i18n.ts). */
export function usersText(): UsersText {
  return dictionaries[lang];
}

export function usersTextFor(l: Lang): UsersText {
  return dictionaries[l];
}
