import { createContext, useContext } from "react";

/** Opens the request detail drawer from anywhere; `enabled` is false when request_log is off. */
export interface RequestLink {
  open: (id: string) => void;
  enabled: boolean;
}

export const RequestLinkContext = createContext<RequestLink>({ open: () => {}, enabled: false });

export function useRequestLink(): RequestLink {
  return useContext(RequestLinkContext);
}
