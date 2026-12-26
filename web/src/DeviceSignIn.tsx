// The confirm page of a device sign-in (#184, part 3), a lazy view in the
// frame of the login screens (Root.tsx). deviceAuthorize.ts took the app's
// request from the address; this view has the server check it (the
// preview), shows what signs in where with the matching code, and confirms
// it with a step-up: the password (and the 2FA code), or a passkey. A
// logged-in browser alone is not enough. The server answers the app's
// loopback redirect with the code, and the page goes there; Cancel goes
// there with error=access_denied (RFC 6749 §4.1.2.1).
//
// An invalid request shows no form and leads nowhere. A 401 (no session,
// or it ended) and the forced screens (a new password, the 2FA setup) are
// the login gate's: api.ts tells it, it shows its screen, and the request
// waits in deviceAuthorize.ts until this view opens again and asks the
// preview once more (the UI does not reload on login).
import { useEffect, useId, useState, type FormEvent } from "react";
import { Button, Form, ListItem, SkeletonText, UnorderedList } from "@carbon/react";
import { PasswordInput, TextInput } from "./fields";
import { ApiError, credentialsChanged, retryAfter } from "./api";
import { passkeyError } from "./Auth";
import { ErrorNotice, Heading } from "./authLayout";
import { deviceApi, type DevicePreview, type DeviceScope, type DeviceStepUp } from "./deviceApi";
import { endDeviceSignIn, pendingDeviceSignIn, type DeviceRequest } from "./deviceAuthorize";
import { deviceClient } from "./Devices";
import { t } from "./i18n";
import { Loading } from "./lazyView";
import { useViewState } from "./urlState";
import { credentialJSON, passkeysSupported, requestOptions } from "./webauthn";

/** Where the page goes: the loopback redirect. Replaceable in tests. */
export const browser = {
  assign: (url: string) => window.location.assign(url),
};

/** The loopback callback of section 4 of the plan, with an optional query and no fragment. */
const loopback = /^http:\/\/(?:127\.0\.0\.1|\[::1\]):([1-9][0-9]{0,4})\/callback(?:\?[^#]*)?$/;

/**
 * Whether url goes to the app on this computer: http://127.0.0.1:PORT/callback
 * or http://[::1]:PORT/callback, PORT 1–65535 without a leading zero, and a
 * query at most. The server already allows nothing else; the page checks
 * again before it navigates (defence in depth), so not even a changed
 * answer sends the code or the user elsewhere.
 */
export function isLoopbackRedirect(url: string): boolean {
  const m = loopback.exec(url);
  return m !== null && Number(m[1]) <= 65535;
}

/** The redirect as the server accepts it in a request: the loopback callback without a query (plan, section 4). */
const canonicalRedirect = /^http:\/\/(?:127\.0\.0\.1|\[::1\]):([1-9][0-9]{0,4})\/callback$/;

/**
 * Whether a request's redirect_uri has the server's exact form. Cancel
 * checks it: in the auditor state the server refused the request before it
 * looked at the redirect, so the page's own check is the only one.
 */
export function isCanonicalRedirect(url: string): boolean {
  const m = canonicalRedirect.exec(url);
  return m !== null && Number(m[1]) <= 65535;
}

/** Cancel's address: the request's redirect with error=access_denied and the state, escaped by URLSearchParams. */
export function cancelURL(r: DeviceRequest): string {
  return `${r.redirect_uri}?${new URLSearchParams({ error: "access_denied", state: r.state }).toString()}`;
}

const scopeText: Record<DeviceScope, () => string> = {
  // It names the offline copy, so confirm allows it with this scope.
  read: () => t.deviceScopeRead,
  sync: () => t.deviceScopeSync,
  annotate: () => t.deviceScopeAnnotate,
};

/** The device limit the server names in its 409 ("you already have 20 devices; …"). */
const limitOf = (err: ApiError) => Number(/\d+/.exec(err.message)?.[0] ?? 20);

/** The session ended or a forced screen is due: the login gate shows its screen. */
const gateTakesOver = (err: ApiError) =>
  (err.status === 401 && err.message === "login required") || err.body.passwordChangeRequired === true || err.body.twoFactorSetupRequired === true;

type Phase =
  | { kind: "none" }
  | { kind: "loading" }
  /** The login gate shows the login or a forced screen; this view waits to be opened again. */
  | { kind: "gate" }
  | { kind: "invalid" }
  | { kind: "auditor" }
  | { kind: "failed"; message: string }
  | { kind: "ready"; preview: DevicePreview }
  | { kind: "limit"; n: number }
  /** The page is on its way to the app. */
  | { kind: "leaving" };

/** The view after a failed preview. */
function previewFailed(err: unknown): Phase {
  if (err instanceof ApiError) {
    if (err.status === 400) return { kind: "invalid" };
    if (err.status === 401 || err.body.passwordChangeRequired === true || err.body.twoFactorSetupRequired === true) return { kind: "gate" };
    if (err.status === 403 && err.message.includes("auditor")) return { kind: "auditor" };
  }
  return { kind: "failed", message: t.failed(err instanceof Error ? err.message : String(err)) };
}

/**
 * The intro sentence with the device's name as an element of its own: bold
 * and isolated (<bdi>), so a name with quotes, words or right-to-left
 * letters cannot pass for the app's label, which comes from the server.
 */
export function DeviceIntro({ name, client }: { name: string; client: string }) {
  const mark = "\u0000";
  const [before = "", after = ""] = t.deviceIntro(mark, client).split(mark);
  return (
    <p className="auth-page__text">
      {before}
      <strong>
        <bdi>{name}</bdi>
      </strong>
      {after}
    </p>
  );
}

export function DeviceSignIn() {
  // Read once: the request stays in deviceAuthorize.ts until it is used.
  const [request] = useState(pendingDeviceSignIn);
  const [phase, setPhase] = useState<Phase>(() => (!request ? { kind: "none" } : isLoopbackRedirect(request.redirect_uri) ? { kind: "loading" } : { kind: "invalid" }));
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [, update] = useViewState();
  const id = useId();

  const checkable = request !== null && isLoopbackRedirect(request.redirect_uri);
  useEffect(() => {
    if (!request || !checkable) return;
    let live = true;
    deviceApi.preview(request).then(
      (preview) => live && setPhase({ kind: "ready", preview }),
      (err: unknown) => live && setPhase(previewFailed(err)),
    );
    return () => {
      live = false;
    };
  }, [request, checkable]);

  const leave = (url: string) => {
    if (!isLoopbackRedirect(url)) {
      setPhase({ kind: "invalid" });
      return;
    }
    endDeviceSignIn();
    setPhase({ kind: "leaving" });
    browser.assign(url);
  };
  const cancel = () => {
    if (!request) return;
    if (!isCanonicalRedirect(request.redirect_uri)) {
      setPhase({ kind: "invalid" });
      return;
    }
    leave(cancelURL(request));
  };
  // The request is given up: the login page no longer mentions the device.
  const toMail = () => {
    endDeviceSignIn();
    update({ view: "" });
  };

  const confirmFailed = (err: unknown, passkey: boolean) => {
    if (!(err instanceof ApiError)) return setError(passkey ? passkeyError(err) : t.failed(err instanceof Error ? err.message : String(err)));
    if (gateTakesOver(err)) return setPhase({ kind: "gate" });
    if (err.status === 400 && !passkey) return setPhase({ kind: "invalid" });
    if (err.status === 403 && err.message.includes("auditor")) return setPhase({ kind: "auditor" });
    if (credentialsChanged(err)) return setError(t.credentialsChanged);
    if (err.status === 409) return setPhase({ kind: "limit", n: limitOf(err) });
    if (err.status === 429 && err.body.code === "device_signins_open") return setError(t.deviceTooMany);
    if (passkey) return setError(err.status === 400 ? t.passkeyFailed : passkeyError(err));
    const wait = retryAfter(err);
    if (wait !== null) return setError(t.tooManyAttempts(wait));
    if (err.status === 401) return setError(err.message.includes("password") ? t.wrongCurrentPassword : t.invalidTwoFactor);
    if (err.status === 403 && err.message.includes("locked")) return setError(t.userLocked);
    setError(t.failed(err.message));
  };

  const confirm = async (stepUp: DeviceStepUp, passkey: boolean) => {
    if (!request || phase.kind !== "ready") return;
    setBusy(true);
    setError("");
    let redirect: string;
    try {
      redirect = await deviceApi.confirm(request, stepUp, phase.preview.scopes.includes("read"));
    } catch (err) {
      setPassword("");
      setCode("");
      setBusy(false);
      confirmFailed(err, passkey);
      return;
    }
    // Nothing of the step-up stays in memory, also if the browser keeps the page.
    setPassword("");
    setCode("");
    leave(redirect);
  };

  const submit = (e: FormEvent) => {
    e.preventDefault();
    void confirm({ currentPassword: password, code }, false);
  };

  const withPasskey = async () => {
    setBusy(true);
    setError("");
    let token: string;
    let cred: PublicKeyCredential | null;
    try {
      const ceremony = await deviceApi.beginPasskey();
      token = ceremony.token;
      cred = (await navigator.credentials.get({ publicKey: requestOptions(ceremony.publicKey) })) as PublicKeyCredential | null;
    } catch (err) {
      setBusy(false);
      setError(err instanceof ApiError && err.status === 409 ? t.deviceNoPasskey : passkeyError(err));
      return;
    }
    if (!cred) {
      setBusy(false);
      return;
    }
    await confirm({ passkey: { token, credential: credentialJSON(cred) } }, true);
  };

  const back = (
    <div>
      <Button kind="ghost" onClick={toMail}>
        {t.backToMailLabel}
      </Button>
    </div>
  );

  switch (phase.kind) {
    case "loading":
    case "gate":
    case "leaving":
      return (
        <Loading>
          <SkeletonText heading width="60%" />
          <SkeletonText paragraph lineCount={4} />
        </Loading>
      );
    case "none":
      return (
        <>
          <Heading title={t.deviceTitle} text={t.deviceStartAgain} />
          {back}
        </>
      );
    case "invalid":
      return (
        <>
          <Heading title={t.deviceTitle} />
          <ErrorNotice text={t.deviceInvalid} alert />
          {back}
        </>
      );
    case "failed":
      return (
        <>
          <Heading title={t.deviceTitle} />
          <ErrorNotice text={phase.message} alert />
          {back}
        </>
      );
    case "auditor":
      return (
        <>
          <Heading title={t.deviceTitle} />
          <ErrorNotice text={t.deviceAuditor} alert />
          <div className="auth-page__actions">
            <Button kind="secondary" onClick={cancel}>
              {t.cancel}
            </Button>
            <Button kind="ghost" onClick={toMail}>
              {t.backToMailLabel}
            </Button>
          </div>
        </>
      );
    case "limit":
      return (
        <>
          <Heading title={t.deviceTitle} />
          <ErrorNotice text={t.deviceLimit(phase.n)} alert />
          <div className="auth-page__actions">
            <Button kind="primary" onClick={() => update({ view: "profile", tab: "devices" })}>
              {t.deviceLimitLink}
            </Button>
            <Button kind="secondary" onClick={cancel}>
              {t.cancel}
            </Button>
          </div>
        </>
      );
  }

  const p = phase.preview;
  const passkeys = p.passkeys && passkeysSupported();
  return (
    <>
      <Heading title={t.deviceTitle} />
      <DeviceIntro name={p.deviceName} client={deviceClient(p.client, p.clientLabel)} />
      <p className="auth-page__text">{t.deviceSignedInAs(p.user)}</p>
      <div>
        <p className="auth-page__text">{t.deviceScopes}</p>
        <UnorderedList>
          {p.scopes.map((s) => (
            <ListItem key={s}>{scopeText[s]?.() ?? s}</ListItem>
          ))}
        </UnorderedList>
      </div>
      <div>
        <p className="auth-page__text">{t.deviceMatch}</p>
        <p className="type-heading-04 app-tabular">{p.matchingCode}</p>
      </div>
      <Form className="auth-page__form" onSubmit={submit}>
        <p className="auth-page__text">{p.twoFactor ? t.apiKeyConfirm2FA : t.deviceConfirmPassword}</p>
        <PasswordInput
          id={`${id}-password`}
          labelText={t.currentPassword}
          showPasswordLabel={t.carbon.showPassword}
          hidePasswordLabel={t.carbon.hidePassword}
          required
          autoComplete="current-password"
          value={password}
          onChange={(e) => setPassword(e.target.value)}
        />
        {p.twoFactor && (
          // Text, not numeric: recovery codes contain letters, so one field takes both.
          <TextInput
            id={`${id}-code`}
            labelText={t.twoFactorCode}
            required
            autoComplete="one-time-code"
            autoCapitalize="none"
            spellCheck={false}
            value={code}
            onChange={(e) => setCode(e.target.value)}
          />
        )}
        {error && <ErrorNotice text={error} alert />}
        <div className="auth-page__actions">
          <Button type="submit" disabled={busy}>
            {t.deviceSubmit}
          </Button>
          <Button kind="secondary" disabled={busy} onClick={cancel}>
            {t.cancel}
          </Button>
        </div>
      </Form>
      {passkeys && (
        <>
          <p className="auth-page__or auth-page__text">{t.or}</p>
          <Button kind="tertiary" className="auth-page__wide" disabled={busy} onClick={() => void withPasskey()}>
            {t.deviceConfirmPasskey}
          </Button>
        </>
      )}
    </>
  );
}
