// Access by address west of UTC (pklnx/archivum#128): at 16:30 on 3 May in
// Los Angeles it is already 4 May in UTC. In its own file: a date
// formatter keeps the zone it was made in.
import { addressZoneCases } from "./test/addressZone";

addressZoneCases("America/Los_Angeles", "2026-05-04T00:30:00Z", "2026-05-04");
