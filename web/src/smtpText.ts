import { lang, type Lang } from "./i18n";

// The texts of SMTP secrets (#395 part 3), of Exchange Online journal
// addresses (keepia/archive#21, part 3) and of the mail server setup: the
// sections on an smtp account's page, the admins' list on the Users page
// and the hint after a lock. Only the lazy Accounts and Users chunks
// import this module, so none of it is in the initial bundle, as
// usersText.ts and settingsText.ts are not.

const secrets = (n: number) => (n === 1 ? "1 SMTP secret" : `${n} SMTP secrets`);
const geheimnisse = (n: number) => (n === 1 ? "1 SMTP-Secret" : `${n} SMTP-Secrets`);
const addresses = (n: number) => (n === 1 ? "1 journal address" : `${n} journal addresses`);
const adressen = (n: number) => (n === 1 ? "1 Journal-Adresse" : `${n} Journal-Adressen`);
/** The usable secrets and journal addresses, those there are, joined by "and". */
const both = (n: number, j: number, word: string, s: (n: number) => string, a: (n: number) => string) =>
  [n > 0 ? s(n) : "", j > 0 ? a(j) : ""].filter(Boolean).join(` ${word} `);

const en = {
  // Mail server setup.
  setupIntro: "Postfix, recipient_bcc_maps (the guide's variant B):",
  setupIntroLogin: "Postfix with a login over TLS, recipient_bcc_maps (the guide's variant B):",
  setupTarget:
    "[127.0.0.1]:2525 is the guide's Docker Compose default (SMTP_BIND, SMTP_PORT): put the address and port at which Postfix reaches the archive.",
  setupTargetLogin:
    "Put a secret of this account (SMTP secrets on its page) in place of mas_…, and the name and port of the archive's SMTP server in place of [archive.customer.example]:587. Postfix needs libsasl2-modules. Several smtp accounts on one mail server need a transport and a password map each:",
  setupNotDedicated: (address: string) =>
    `No address of this account is in a domain used only for the archive. The transport line routes a whole domain to the archive, so these lines use ${address}: add it to the account, or another address in such a domain.`,
  // The section on the account's page.
  title: "SMTP secrets",
  intro: "The mail server logs in with the user name and a secret to hand over this account's copies. A secret is shown only once, when it is created.",
  authOff: "The SMTP server runs without logins (KEEPIA_ARCHIVE_SMTP_AUTH=off): mail servers do not need a secret now.",
  username: "User name",
  none: "No secret yet: a mail server cannot log in for this account.",
  colSecret: "Secret",
  colCreated: "Created",
  colValidUntil: "Valid until",
  noEnd: "until replaced",
  state: (s: string): string => ({ active: "active", expiring: "expiring", expired: "expired", revoked: "revoked" })[s] ?? s,
  newSecret: "New secret",
  newSecretTitle: (account: string) => `New SMTP secret for “${account}”`,
  grace: "The current secret stays valid",
  graceDays: (n: number) => (n === 0 ? "No, revoke it at once" : n === 1 ? "For 1 day" : `For ${n} days`),
  graceHelp:
    "Time to put the new secret into the mail server. At most two secrets work at a time: a new one revokes a secret that is already expiring.",
  create: "Create secret",
  created: "Copy the secret now: it is shown only once. Closing this dialog removes it from the page.",
  secret: "Secret",
  mapLine: "Line for /etc/postfix/archive_sasl",
  previousExpires: (when: string) => `The previous secret works until ${when}.`,
  previousRevoked: "The previous secret is revoked.",
  revoke: "Revoke",
  revokeLabel: (hint: string) => `Revoke mas_…${hint}`,
  revokeTitle: (hint: string) => `Revoke the SMTP secret mas_…${hint}?`,
  revokeText:
    "A mail server that logs in with it can no longer hand over mail. Its copies wait in its queue until it logs in with another secret.",
  revoked: (hint: string) => `The SMTP secret mas_…${hint} is revoked.`,
  // Exchange Online journal addresses on the account's page (keepia/archive#21).
  journalTitle: "Exchange Online journal addresses",
  journalIntro:
    "Exchange Online cannot log in: it delivers this account's journal reports to a journal address, whose part before the @ is as secret as an SMTP secret. An address is shown only once, when it is created.",
  journalSmtpOff: "The SMTP server is off (KEEPIA_ARCHIVE_SMTP_LISTEN is not set): journal addresses receive nothing.",
  journalAuthOff:
    "The SMTP server runs without logins (KEEPIA_ARCHIVE_SMTP_AUTH=off): mail to journal addresses is refused. They work only with KEEPIA_ARCHIVE_SMTP_AUTH=required.",
  journalMicrosoftOff:
    "Exchange Online cannot deliver yet: the operator turns its path on with KEEPIA_ARCHIVE_SMTP_MICROSOFT_NETWORKS=builtin and publishes port 25.",
  journalHostnameUnset:
    "KEEPIA_ARCHIVE_SMTP_HOSTNAME is not set, so a new journal address is shown without its host name. Set it to the name in the SMTP server's certificate and restart the web server; the machine's own name, which is what a container uses without it, does not work for Exchange Online.",
  journalNone: "No journal address yet: Exchange Online cannot deliver journal reports for this account.",
  colAddress: "Address",
  newJournal: "New journal address",
  newJournalTitle: (account: string) => `New journal address for “${account}”`,
  journalGrace: "The current journal address stays valid",
  journalGraceHelp:
    "Time to change the journal rule in Exchange Online. At most two journal addresses work at a time: a new one revokes one that is already expiring.",
  createJournal: "Create address",
  journalCreated: "Copy the address now: it is shown only once. Closing this dialog removes it from the page.",
  journalAddress: "Journal address",
  journalLocalPart:
    "Journal address, the part before the @ (the host name after it is not known here: KEEPIA_ARCHIVE_SMTP_HOSTNAME is not set or the SMTP server is off)",
  journalRuleLine: "Journal rule (Exchange Online PowerShell)",
  previousJournalExpires: (when: string) => `The previous journal address works until ${when}.`,
  previousJournalRevoked: "The previous journal address is revoked.",
  journalRevokeLabel: (hint: string) => `Revoke journal-…${hint}`,
  journalRevokeTitle: (hint: string) => `Revoke the journal address journal-…${hint}?`,
  journalRevokeText:
    "Exchange Online can no longer deliver to it: its journal reports are refused and go to the tenant's alternate journaling mailbox, from where the operator imports them with import --exchange-reports.",
  journalRevoked: (hint: string) => `The journal address journal-…${hint} is revoked.`,
  journalSetup: "Exchange Online setup, in Exchange Online PowerShell: the alternate journaling mailbox, a connector to the archive, and the journal rule:",
  journalSetupNote: (host: string) =>
    `Put a monitored mailbox outside Microsoft 365 and outside the archive in place of alternate-journal@customer.example, and the journal address, shown when it is created, in place of journal-…@${host}. The connector delivers to port 25 and checks the archive's certificate for ${host}.`,
  // The admins' list on the Users page.
  adminTitle: "SMTP secrets and journal addresses",
  adminIntro:
    "The secrets mail servers log in with, and the journal addresses Exchange Online delivers to, of every smtp account. Locking a user does not stop them; revoke them here. New ones are created by the account's owner on the account's page.",
  colKind: "Kind",
  colCredential: "Secret or address",
  kind: (k: string): string => (k === "journal" ? "journal address" : "secret"),
  colAccount: "Account",
  colOwner: "Owner",
  noOwner: "none",
  accountRemoved: "removed",
  lockHint: (user: string, n: number, j = 0) =>
    `${both(n, j, "and", secrets, addresses)} of smtp accounts that ${user} owns still work: a lock does not stop mail servers or Exchange Online from handing over journal copies. Revoke them if they may be misused.`,
  lockHintLink: "Go to SMTP secrets and journal addresses",
};

const de: typeof en = {
  setupIntro: "Postfix, recipient_bcc_maps (Variante B der Anleitung):",
  setupIntroLogin: "Postfix mit Anmeldung über TLS, recipient_bcc_maps (Variante B der Anleitung):",
  setupTarget:
    "[127.0.0.1]:2525 ist der Docker-Compose-Standard der Anleitung (SMTP_BIND, SMTP_PORT): Trage Adresse und Port ein, unter denen Postfix das Archiv erreicht.",
  setupTargetLogin:
    "Setze statt mas_… ein Secret dieses Kontos ein (SMTP-Secrets auf seiner Seite) und statt [archive.customer.example]:587 Name und Port des SMTP-Servers des Archivs. Postfix braucht libsasl2-modules. Mehrere Journaling-Konten auf einem Mailserver brauchen je einen eigenen Transport und eine eigene Passwort-Tabelle:",
  setupNotDedicated: (address) =>
    `Keine Adresse dieses Kontos liegt in einer Domain, die nur das Archiv empfängt. Die Transport-Zeile leitet eine ganze Domain zum Archiv, deshalb verwenden diese Zeilen ${address}: Füge sie dem Konto hinzu oder eine andere Adresse in einer solchen Domain.`,
  title: "SMTP-Secrets",
  intro:
    "Der Mailserver meldet sich mit dem Benutzernamen und einem Secret an, um die Kopien dieses Kontos abzugeben. Ein Secret wird nur einmal angezeigt, beim Erstellen.",
  authOff: "Der SMTP-Server läuft ohne Anmeldung (KEEPIA_ARCHIVE_SMTP_AUTH=off): Mailserver brauchen zurzeit kein Secret.",
  username: "Benutzername",
  none: "Noch kein Secret: Kein Mailserver kann sich für dieses Konto anmelden.",
  colSecret: "Secret",
  colCreated: "Erstellt",
  colValidUntil: "Gültig bis",
  noEnd: "bis es ersetzt wird",
  state: (s) => ({ active: "aktiv", expiring: "läuft ab", expired: "abgelaufen", revoked: "widerrufen" })[s] ?? s,
  newSecret: "Neues Secret",
  newSecretTitle: (account) => `Neues SMTP-Secret für „${account}“`,
  grace: "Das aktuelle Secret bleibt gültig",
  graceDays: (n) => (n === 0 ? "Nein, sofort widerrufen" : n === 1 ? "1 Tag lang" : `${n} Tage lang`),
  graceHelp:
    "Zeit, das neue Secret im Mailserver einzutragen. Höchstens zwei Secrets gelten zugleich: Ein neues widerruft ein Secret, das schon abläuft.",
  create: "Secret erstellen",
  created: "Kopiere das Secret jetzt: Es wird nur einmal angezeigt. Wenn du diesen Dialog schließt, verschwindet es von der Seite.",
  secret: "Secret",
  mapLine: "Zeile für /etc/postfix/archive_sasl",
  previousExpires: (when) => `Das bisherige Secret gilt bis ${when}.`,
  previousRevoked: "Das bisherige Secret ist widerrufen.",
  revoke: "Widerrufen",
  revokeLabel: (hint) => `mas_…${hint} widerrufen`,
  revokeTitle: (hint) => `SMTP-Secret mas_…${hint} widerrufen?`,
  revokeText:
    "Ein Mailserver, der sich damit anmeldet, kann keine Mails mehr abgeben. Seine Kopien warten in seiner Queue, bis er sich mit einem anderen Secret anmeldet.",
  revoked: (hint) => `Das SMTP-Secret mas_…${hint} ist widerrufen.`,
  journalTitle: "Journal-Adressen für Exchange Online",
  journalIntro:
    "Exchange Online kann sich nicht anmelden: Es liefert die Journalberichte dieses Kontos an eine Journal-Adresse, deren Teil vor dem @ so geheim ist wie ein SMTP-Secret. Eine Adresse wird nur einmal angezeigt, beim Erstellen.",
  journalSmtpOff: "Der SMTP-Server ist aus (KEEPIA_ARCHIVE_SMTP_LISTEN ist nicht gesetzt): Journal-Adressen empfangen nichts.",
  journalAuthOff:
    "Der SMTP-Server läuft ohne Anmeldung (KEEPIA_ARCHIVE_SMTP_AUTH=off): Mails an Journal-Adressen werden abgelehnt. Sie funktionieren nur mit KEEPIA_ARCHIVE_SMTP_AUTH=required.",
  journalMicrosoftOff:
    "Exchange Online kann noch nicht liefern: Der Betreiber schaltet den Weg mit KEEPIA_ARCHIVE_SMTP_MICROSOFT_NETWORKS=builtin ein und veröffentlicht Port 25.",
  journalHostnameUnset:
    "KEEPIA_ARCHIVE_SMTP_HOSTNAME ist nicht gesetzt, deshalb wird eine neue Journal-Adresse ohne Hostnamen angezeigt. Setze die Variable auf den Namen im Zertifikat des SMTP-Servers und starte den Webserver neu; der eigene Name der Maschine, den ein Container ohne sie verwendet, funktioniert bei Exchange Online nicht.",
  journalNone: "Noch keine Journal-Adresse: Exchange Online kann für dieses Konto keine Journalberichte liefern.",
  colAddress: "Adresse",
  newJournal: "Neue Journal-Adresse",
  newJournalTitle: (account) => `Neue Journal-Adresse für „${account}“`,
  journalGrace: "Die aktuelle Journal-Adresse bleibt gültig",
  journalGraceHelp:
    "Zeit, die Journalregel in Exchange Online zu ändern. Höchstens zwei Journal-Adressen gelten zugleich: Eine neue widerruft eine, die schon abläuft.",
  createJournal: "Adresse erstellen",
  journalCreated: "Kopiere die Adresse jetzt: Sie wird nur einmal angezeigt. Wenn du diesen Dialog schließt, verschwindet sie von der Seite.",
  journalAddress: "Journal-Adresse",
  journalLocalPart:
    "Journal-Adresse, der Teil vor dem @ (der Hostname dahinter ist hier nicht bekannt: KEEPIA_ARCHIVE_SMTP_HOSTNAME ist nicht gesetzt oder der SMTP-Server ist aus)",
  journalRuleLine: "Journalregel (Exchange Online PowerShell)",
  previousJournalExpires: (when) => `Die bisherige Journal-Adresse gilt bis ${when}.`,
  previousJournalRevoked: "Die bisherige Journal-Adresse ist widerrufen.",
  journalRevokeLabel: (hint) => `journal-…${hint} widerrufen`,
  journalRevokeTitle: (hint) => `Journal-Adresse journal-…${hint} widerrufen?`,
  journalRevokeText:
    "Exchange Online kann nicht mehr an sie liefern: Ihre Journalberichte werden abgelehnt und gehen an das alternative Journalpostfach des Mandanten, aus dem der Betreiber sie mit import --exchange-reports importiert.",
  journalRevoked: (hint) => `Die Journal-Adresse journal-…${hint} ist widerrufen.`,
  journalSetup:
    "Einrichtung in Exchange Online, in Exchange Online PowerShell: das alternative Journalpostfach, ein Connector zum Archiv und die Journalregel:",
  journalSetupNote: (host) =>
    `Setze statt alternate-journal@customer.example ein überwachtes Postfach außerhalb von Microsoft 365 und außerhalb des Archivs ein und statt journal-…@${host} die Journal-Adresse, die beim Erstellen angezeigt wird. Der Connector liefert an Port 25 und prüft das Zertifikat des Archivs für ${host}.`,
  adminTitle: "SMTP-Secrets und Journal-Adressen",
  adminIntro:
    "Die Secrets, mit denen sich Mailserver anmelden, und die Journal-Adressen, an die Exchange Online liefert, von allen Journaling-Konten. Eine Sperre stoppt sie nicht; widerrufe sie hier. Neue erstellt der Besitzer des Kontos auf dessen Seite.",
  colKind: "Art",
  colCredential: "Secret oder Adresse",
  kind: (k) => (k === "journal" ? "Journal-Adresse" : "Secret"),
  colAccount: "Konto",
  colOwner: "Besitzer",
  noOwner: "keiner",
  accountRemoved: "entfernt",
  lockHint: (user, n, j = 0) =>
    `${both(n, j, "und", geheimnisse, adressen)} von Journaling-Konten, die ${user} besitzt, gelten weiter: Eine Sperre hindert Mailserver und Exchange Online nicht daran, Journal-Kopien abzugeben. Widerrufe sie, wenn sie missbraucht werden könnten.`,
  lockHintLink: "Zu den SMTP-Secrets und Journal-Adressen",
};

const dictionaries = { en, de } satisfies Record<Lang, typeof en>;

export type SmtpText = typeof en;

/** The texts in the current UI language (the live lang binding of i18n.ts). */
export function smtpText(): SmtpText {
  return dictionaries[lang];
}

export function smtpTextFor(l: Lang): SmtpText {
  return dictionaries[l];
}
