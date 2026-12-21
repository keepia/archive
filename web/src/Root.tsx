import { App } from "./App";
import { AuthGate } from "./Auth";
import { Brand, Centered } from "./authLayout";
import { deviceView } from "./deviceAuthorize";
import { LazyView, lazyNamed } from "./lazyView";
import { useViewState } from "./urlState";
import type { Session } from "./api";

// The confirm page of a device sign-in (#184, part 3) is rare: its own chunk.
const DeviceSignIn = lazyNamed(() => import("./DeviceSignIn"), "DeviceSignIn");

/**
 * The app behind the login gate. A switch to another auditor grant (#393)
 * starts the app afresh (its key): nothing of the last case stays.
 */
export function Root() {
  return (
    <AuthGate>
      {(session, logout, logoutError, update) => <SignedIn session={session} logout={logout} logoutError={logoutError} update={update} />}
    </AuthGate>
  );
}

interface SignedInProps {
  session: Session;
  logout: () => void;
  logoutError: string;
  update: (s: Session) => void;
}

/**
 * A logged-in user's screen: the app, or the confirm page of a device
 * sign-in (view=device-sign-in, #184) in the frame of the login screens,
 * without the app's shell and its requests.
 */
function SignedIn({ session, logout, logoutError, update }: SignedInProps) {
  const [state] = useViewState();
  if (state.view === deviceView) {
    return (
      <Centered>
        <Brand />
        <LazyView inline>
          <DeviceSignIn />
        </LazyView>
      </Centered>
    );
  }
  return (
    <App
      key={session.grant?.id ?? 0}
      user={session.user}
      auditor={session.grant && { grant: session.grant, grants: session.grants ?? [], switched: update }}
      logout={logout}
      logoutError={logoutError}
    />
  );
}
