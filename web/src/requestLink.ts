import { createContext, useContext } from "react";

export interface RequestOpenOptions {
  /** Scroll to this message of the request (its position among the request's messages). */
  message?: number;
  /** Mark this text wherever it occurs in the recorded conversation. */
  highlight?: string;
}

/** Opens the request detail drawer from anywhere; `enabled` is false when request_log is off. */
export interface RequestLink {
  open: (id: string, options?: RequestOpenOptions) => void;
  enabled: boolean;
}

export const RequestLinkContext = createContext<RequestLink>({ open: () => {}, enabled: false });

export function useRequestLink(): RequestLink {
  return useContext(RequestLinkContext);
}
