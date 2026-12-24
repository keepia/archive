import { useCallback, useEffect, useLayoutEffect, useRef, useState, type FormEvent, type ReactNode } from "react";
import { Button, Form } from "@carbon/react";
import { PasswordInput, TextInput } from "./fields";
import { ApiError, UNAUTHORIZED_EVENT, passkeyApi, retryAfter, sessionApi, unknownPasskey, type Session, type SessionState } from "./api";
import { applySettings, prepare, t } from "./i18n";
import { Brand, Centered, ErrorNotice, Heading } from "./authLayout";
import { forgetSetupToken, takeSetupToken } from "./setupLink";
import { autofillSupported, browserError, credentialJSON, forgetPasskey, passkeysSupported, requestOptions } from "./webauthn";
import { LazyView, lazyNamed } from "./lazyView";
import { endDeviceSignIn, pendingDeviceSignIn } from "./deviceAuthorize";

// The forced screens after login are rare; their forms come with the Profile
// view's chunk (#288), so the login page does not carry them.
const PasswordForm = lazyNamed(() => import("./Profile"), "PasswordForm");
const TwoFactorSetup = lazyNamed(() => import("./Profile"), "TwoFactorSetup");
// An auditor's grant choice (#393) comes with the auditor shell's chunk.
const GrantChoice = lazyNamed(() => import("./AuditorShell"), "GrantChoice");
// The page of a setup link (#396) is used once per instance.
const SetupPage = lazyNamed(() => import("./Setup"), "SetupPage");
// So is the notice without any user: an instance shows it once, before its
// first admin exists.
const SetupNotice = lazyNamed(() => import("./Setup"), "SetupNotice");

type GateState = SessionState | { loading: true } | { error: string };

/**
 * While a device sign-in waits (#184, part 3), a line on the login and the
 * forced screens says why the user is here: the confirm page follows.
 */
function DeviceHint({ text }: { text: string }) {
  return pendingDeviceSignIn() ? <p className="auth-page__text">{text}</p> : null;
}

interface Props {
  /**
   * Renders the app for a logged-in user. logoutError is the reason the last
   * Log out failed ("" if it did not); the user is still signed in. update
   * replaces the session, e.g. after an auditor switched grants (#393).
   */
  children: (session: Session, logout: () => void, logoutError: string, update: (s: Session) => void) => ReactNode;
}

/**
 * Shows the app only with a valid session. Without one it shows the login
 * page, the setup page of a setup link (#396), or how to create the first
 * admin. Any 401 from the API (the session
 * ended) brings the login page back; the URL is kept, so the user returns
 * to the same view after logging in.
 *
 * Until the forced steps are done (a new password, the 2FA setup, an
 * auditor's grant choice) only their screens show, and the app with its
 * requests does not start: the server refuses those requests then, and
 * records each refusal of an auditor (#441).
 */
export function AuthGate({ children }: Props) {
  const [state, setGateState] = useState<GateState>({ loading: true });
  // The token of a setup link (#396), taken from the address at the first
  // render and kept until it is used or of no use.
  const [setupToken, setSetupToken] = useState(takeSetupToken);
  const dropSetupToken = useCallback(() => {
    forgetSetupToken();
    setSetupToken(null);
  }, []);
  // Why the last Log out failed. Any change of the gate state drops it, so a
  // stale alert never comes back after a new login.
  const [logoutError, setLogoutError] = useState("");

  // The user's settings apply before the app renders: until then only the
  // empty background (with a hidden "Loading…" status) or the login page is
  // on screen. No skeleton: a login-shaped one would flash before the mail
  // view on every start (#287).
  // A user whose language is not the loaded one waits for it (the gate stays
  // in its hidden status). The answer of the newest check wins: an older one
  // that finishes later changes nothing.
  const latest = useRef(0);
  const apply = useCallback((s: GateState, id: number) => {
    const done = () => {
      if (id !== latest.current) return;
      if ("user" in s && s.user) applySettings({ language: s.user.language, locale: s.user.locale });
      setGateState(s);
      setLogoutError("");
    };
    if ("user" in s && s.user) {
      prepare({ language: s.user.language, locale: s.user.locale }).then(done, (err: unknown) => {
        if (id === latest.current) {
          setGateState({ error: err instanceof Error ? err.message : String(err) });
          setLogoutError("");
        }
      });
    } else {
      done();
    }
  }, []);

  const setState = useCallback((s: GateState) => apply(s, ++latest.current), [apply]);

  const check = useCallback(() => {
    const id = ++latest.current;
    sessionApi.get().then(
      (s) => apply(s, id),
      (err: unknown) => apply({ error: err instanceof Error ? err.message : String(err) }, id),
    );
  }, [apply]);

  useEffect(() => {
    check();
    window.addEventListener(UNAUTHORIZED_EVENT, check);
    return () => window.removeEventListener(UNAUTHORIZED_EVENT, check);
  }, [check]);

  // A setup link opened in a browser that is logged in is of no use.
  const loggedIn = "user" in state && !!state.user;
  useEffect(() => {
    if (loggedIn && setupToken !== null) dropSetupToken();
  }, [loggedIn, setupToken, dropSetupToken]);

  if ("loading" in state) {
    return (
      <Centered>
        <p role="status" className="cds--visually-hidden">
          {t.loading}
        </p>
      </Centered>
    );
  }
  if ("error" in state) {
    return (
      <Centered>
        <ErrorNotice text={t.failed(state.error)} />
        <div>
          <Button onClick={check}>{t.retry}</Button>
        </div>
      </Centered>
    );
  }
  if (state.user) {
    // A failed DELETE leaves the session (and its cookie) alive: the user
    // stays on the current screen, signed in, with the reason; Log out again
    // retries. An ended session answers 204; then the gate reads the session
    // again, so the login page has the server's passkey origin (#380).
    const logout = () => {
      setLogoutError("");
      sessionApi.logout().then(
        () => {
          // A device sign-in that waits is this user's: the next login,
          // perhaps another user's, does not inherit it (#184).
          endDeviceSignIn();
          check();
        },
        (err: unknown) => setLogoutError(t.logoutFailed(err instanceof Error ? err.message : String(err))),
      );
    };
    if (state.user.mustChangePassword) {
      const user = state.user;
      return (
        <Centered>
          <Brand />
          <Heading title={t.chooseOwnPassword} text={t.chooseOwnPasswordText} />
          <DeviceHint text={t.deviceAfterSetup} />
          <div className="auth-page__form">
            <LazyView inline>
              {/* The rest of the session (an auditor's grants) stays. */}
              <PasswordForm done={() => setState({ ...state, user: { ...user, mustChangePassword: false } })} />
            </LazyView>
          </div>
          <div>
            <Button kind="ghost" onClick={logout}>
              {t.logOut}
            </Button>
          </div>
          {logoutError && <ErrorNotice text={logoutError} alert />}
        </Centered>
      );
    }
    if (state.user.twoFactorRequired && !state.user.twoFactorEnabled) {
      return (
        <Centered>
          <Brand />
          <Heading title={t.twoFactorSetup} text={t.twoFactorRequired} />
          <DeviceHint text={t.deviceAfterSetup} />
          <div className="auth-page__form">
            <LazyView inline>
              <TwoFactorSetup user={state.user.name} onDone={() => check()} />
            </LazyView>
          </div>
          <div>
            <Button kind="ghost" onClick={logout}>
              {t.logOut}
            </Button>
          </div>
          {logoutError && <ErrorNotice text={logoutError} alert />}
        </Centered>
      );
    }
    if (state.user.auditor && (state.grantSelectionRequired || !state.grant)) {
      return (
        <Centered>
          <Brand />
          <LazyView inline>
            <GrantChoice grants={state.grants ?? []} done={setState} logout={logout} />
          </LazyView>
          {logoutError && <ErrorNotice text={logoutError} alert />}
        </Centered>
      );
    }
    return children(state, logout, logoutError, setState);
  }
  if (setupToken !== null) {
    return (
      <LazyView>
        <SetupPage
          token={setupToken}
          setup={state.setup}
          done={(s: Session) => {
            dropSetupToken();
            setState(s);
          }}
          toLogin={() => {
            dropSetupToken();
            check();
          }}
        />
      </LazyView>
    );
  }
  if (state.setupRequired) {
    return (
      <LazyView>
        <SetupNotice check={check} setup={state.setup} />
      </LazyView>
    );
  }
  return <LoginPage done={setState} passkeyOrigin={state.passkeyOrigin} />;
}

function loginError(err: unknown): string {
  const wait = retryAfter(err);
  if (wait !== null) return t.tooManyAttempts(wait);
  if (err instanceof ApiError && err.status === 401) return t.wrongLogin;
  if (err instanceof ApiError && err.status === 403 && err.message.includes("locked")) return t.userLocked;
  return t.failed(err instanceof Error ? err.message : String(err));
}

export function passkeyError(err: unknown): string {
  const wait = retryAfter(err);
  if (wait !== null) return t.tooManyAttempts(wait);
  const name = browserError(err);
  if (name === "NotAllowedError" || name === "AbortError") return t.passkeyCancelled;
  if (unknownPasskey(err)) return t.passkeyUnknown;
  if (err instanceof ApiError && err.status === 401) return err.message.includes("expired") ? t.passkeyExpired : t.passkeyFailed;
  if (err instanceof ApiError && err.status === 403 && err.message.includes("locked")) return t.userLocked;
  return t.failed(err instanceof Error ? err.message : String(err));
}

function LoginPage({ done, passkeyOrigin }: { done: (s: Session) => void; passkeyOrigin?: string }) {
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [challenge, setChallenge] = useState<string | null>(null);

  // Passkeys work only at the server's public URL.
  const passkeys = !!passkeyOrigin && passkeyOrigin === window.location.origin && passkeysSupported();
  // The running passkey request; a new one (or leaving the page) aborts it.
  const pending = useRef<AbortController | null>(null);
  const doneRef = useRef(done);
  doneRef.current = done;

  const passkeyLogin = useCallback(
    async (autofill: boolean): Promise<void> => {
      pending.current?.abort();
      const ctrl = new AbortController();
      pending.current = ctrl;
      let token: string;
      let cred: PublicKeyCredential | null;
      try {
        const ceremony = await passkeyApi.beginLogin();
        token = ceremony.token;
        cred = (await navigator.credentials.get({
          publicKey: requestOptions(ceremony.publicKey),
          signal: ctrl.signal,
          ...(autofill ? { mediation: "conditional" as CredentialMediationRequirement } : {}),
        })) as PublicKeyCredential | null;
      } catch (err) {
        // Autofill fails quietly; it is only an offer. After a failed
        // button press, offer it again.
        if (!ctrl.signal.aborted && !autofill) {
          setError(passkeyError(err));
          if (await autofillSupported()) void passkeyLogin(true);
        }
        return;
      }
      if (!cred || ctrl.signal.aborted) return;
      setBusy(true);
      setError("");
      try {
        doneRef.current(await passkeyApi.finishLogin(token, credentialJSON(cred)));
      } catch (err) {
        const unknown = unknownPasskey(err);
        if (unknown) await forgetPasskey(unknown.rpId, unknown.credentialId);
        setError(passkeyError(err));
        setBusy(false);
        // Offer the autofill again for the next try.
        if (await autofillSupported()) void passkeyLogin(true);
      }
    },
    [],
  );

  useEffect(() => {
    if (!passkeys || challenge) return;
    let stopped = false;
    void autofillSupported().then((ok) => {
      if (ok && !stopped) void passkeyLogin(true);
    });
    return () => {
      stopped = true;
      pending.current?.abort();
    };
  }, [passkeys, challenge, passkeyLogin]);

  // Into the code field when the second step replaces the first: its form
  // first, then the field, in the same task. Measured with VoiceOver in
  // Safari: the empty field focused alone, as autoFocus does, is not
  // announced (pklnx/archivum#254). The form takes the focus only for this
  // moment, so a click on it later does not focus it.
  const codeField = useRef<HTMLInputElement>(null);
  useLayoutEffect(() => {
    const form = codeField.current?.form;
    if (!challenge || !form) return;
    form.tabIndex = -1;
    form.focus();
    codeField.current?.focus();
    form.removeAttribute("tabindex");
  }, [challenge]);

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      const result = await sessionApi.login(username, password);
      if (result.user) done(result as Session);
      else if (result.twoFactorRequired && result.challenge) {
        // Second step. The code field reuses the password state: clear it,
        // so the password is never shown in the visible code field.
        setChallenge(result.challenge);
        setPassword("");
        setBusy(false);
      }
      else throw new Error("invalid login response");
    } catch (err) {
      setError(loginError(err));
      setPassword("");
      setBusy(false);
    }
  };

  // The second step: the code from the authenticator app or a recovery code.
  const submitCode = async (e: FormEvent) => {
    e.preventDefault();
    if (!challenge) return;
    setBusy(true);
    setError("");
    try {
      done(await sessionApi.login2FA(challenge, password));
    } catch (err) {
      if (err instanceof ApiError && err.status === 401 && err.message.includes("expired")) {
        // The challenge is gone: it expired, or it took its last code
        // ("too many wrong codes; the login has expired, log in again").
        setChallenge(null);
        setError(err.message.includes("too many wrong codes") ? t.twoFactorTooManyCodes : t.twoFactorExpired);
      } else {
        setError(err instanceof ApiError && err.status === 401 ? t.invalidTwoFactor : loginError(err));
      }
      setPassword("");
      setBusy(false);
    }
  };

  if (challenge) {
    return (
      <Centered>
        <Brand />
        <Heading title={t.twoFactorLogin} text={t.twoFactorLoginText} />
        <DeviceHint text={t.deviceLoginFirst} />
        <Form className="auth-page__form" onSubmit={(e) => void submitCode(e)}>
          {/* Text, not numeric: recovery codes contain letters, so one field takes both. */}
          <TextInput
            id="login-code"
            ref={codeField}
            labelText={t.twoFactorCode}
            required
            autoComplete="one-time-code"
            autoCapitalize="none"
            spellCheck={false}
            value={password}
            onChange={(e) => setPassword(e.target.value)}
          />
          {error && <ErrorNotice text={error} alert />}
          <Button type="submit" className="auth-page__wide" disabled={busy}>
            {busy ? t.loggingIn : t.logIn}
          </Button>
        </Form>
      </Centered>
    );
  }
  return (
    <Centered>
      <Brand />
      <DeviceHint text={t.deviceLoginFirst} />
      <Form className="auth-page__form" onSubmit={(e) => void submit(e)}>
        <TextInput
          id="login-user"
          labelText={t.userName}
          required
          autoFocus
          autoCapitalize="none"
          autoComplete={passkeys ? "username webauthn" : "username"}
          spellCheck={false}
          value={username}
          onChange={(e) => setUsername(e.target.value)}
        />
        <PasswordInput
          id="login-password"
          labelText={t.fieldPassword}
          showPasswordLabel={t.carbon.showPassword}
          hidePasswordLabel={t.carbon.hidePassword}
          required
          autoComplete="current-password"
          value={password}
          onChange={(e) => setPassword(e.target.value)}
        />
        {error && <ErrorNotice text={error} alert />}
        <Button type="submit" className="auth-page__wide" disabled={busy}>
          {busy ? t.loggingIn : t.logIn}
        </Button>
      </Form>
      {passkeys && (
        <>
          <p className="auth-page__or auth-page__text">{t.or}</p>
          <Button
            kind="tertiary"
            className="auth-page__wide"
            disabled={busy}
            onClick={() => {
              setError("");
              void passkeyLogin(false);
            }}
          >
            {t.passkeySignIn}
          </Button>
        </>
      )}
    </Centered>
  );
}
