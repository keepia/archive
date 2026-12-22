// Access by address east of UTC (pklnx/archivum#128): at 08:30 on 5 May in
// Tokyo it is still 4 May in UTC. In its own file: a date formatter keeps
// the zone it was made in.
import { addressZoneCases } from "./test/addressZone";

addressZoneCases("Asia/Tokyo", "2026-05-04T23:30:00Z", "2026-05-04");
