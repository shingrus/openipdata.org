/** A database file: geo is GeoLite2-City layout, asn is GeoLite2-ASN layout. */
export type Database = 'geo' | 'asn';

export interface DownloadOptions {
  /**
   * Default: OPENIPDATA_DIR; else %LOCALAPPDATA%\openipdata on Windows;
   * else $XDG_CACHE_HOME/openipdata, else ~/.cache/openipdata.
   */
  dir?: string;
  /** Default: both. */
  which?: Database[];
  /** Download even when the local file is current or cannot be checked. */
  force?: boolean;
  /** Folder URL of the files, ending in "/". */
  baseUrl?: string;
  /** GitHub API URL of the release, for the sha256 digests. */
  apiUrl?: string;
  /** Largest file accepted, in bytes. Default 500 MB. */
  maxBytes?: number;
  /** Time limit for one file. Default 10 minutes. */
  timeoutMs?: number;
  /**
   * Called when the sha256 check is skipped, and when a GITHUB_TOKEN that GitHub
   * rejects is dropped. Default: process.emitWarning.
   */
  onWarning?: (message: string) => void;
}

export interface DownloadResult {
  path: string;
  /** False when the local file was already current, or was kept because it could not be checked. */
  updated: boolean;
  /** False when the sha256 check was skipped. */
  verified: boolean;
}

export interface Names {
  en?: string;
  [language: string]: string | undefined;
}

export interface AsnRecord {
  autonomous_system_number?: number;
  autonomous_system_organization?: string;
  /** Short network handle, for example GOOGLE. */
  name?: string;
  /** Country where the network is registered. */
  country_code?: string;
}

/** A GeoLite2-City record plus the ASN record. Any field can be absent. */
export interface LookupResult {
  continent?: { code?: string; geoname_id?: number; names?: Names };
  country?: { iso_code?: string; geoname_id?: number; is_in_european_union?: boolean; names?: Names };
  city?: { geoname_id?: number; names?: Names };
  location?: { latitude?: number; longitude?: number; time_zone?: string };
  traits?: { is_anycast?: boolean };
  city_source?: string;
  asn?: AsnRecord;
  [key: string]: unknown;
}

/** The answer of the JSON API. Unknown values are absent. */
export interface ApiResult {
  ip?: string;
  continent_code?: string;
  continent_name?: string;
  country_code?: string;
  country_name?: string;
  in_eu?: boolean;
  city_name?: string;
  latitude?: number;
  longitude?: number;
  timezone?: string;
  asn?: number;
  as_name?: string;
  org?: string;
  prefix?: string;
  connection?: string;
  hosting?: boolean;
  risk_score?: number;
  risk_level?: string;
  risk_reasons?: string[];
  /** Set instead of the data, in a bulk answer, for an address it cannot answer. */
  error?: string;
  [key: string]: unknown;
}

export interface ApiOptions {
  /** Default https://openipdata.org */
  baseUrl?: string;
  /** Default 30 seconds. */
  timeoutMs?: number;
}

export class OpenIPDataError extends Error {
  /** HTTP status, when the error is an HTTP answer. */
  status?: number;
  /** On a partly failed download(): the results of the files that succeeded. */
  result?: Partial<Record<Database, DownloadResult>>;
}

export function defaultDir(): string;
export function download(options?: DownloadOptions): Promise<Partial<Record<Database, DownloadResult>>>;
/** Looks an address up in the downloaded files; null when it is in neither. */
export function lookup(ip: string, options?: { dir?: string }): Promise<LookupResult | null>;
/** Forgets the open readers: the next lookup opens the files again. */
export function reload(): void;
export function api(ip: string, options?: ApiOptions): Promise<ApiResult>;
/** At most 1000 addresses. */
export function apiBulk(ips: string[], options?: ApiOptions): Promise<ApiResult[]>;
