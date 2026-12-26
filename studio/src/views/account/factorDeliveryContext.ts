import { createContext } from "react";
import type { FactorResult } from "@/api/mfa";

// The provider outlives the enrollment form. The first enrollment replaces
// the session, which can also replace the whole role shell.
export type FactorChange = "finish" | "regenerate" | "remove";
export const FactorDelivery = createContext<((result: FactorResult, change: FactorChange) => Promise<void>) | null>(null);

// A password replacement also remounts the whole role shell. Only its
// confirmation (never the password itself) follows the resulting identity.
export const PasswordUpdated = createContext<((generation: number) => void) | null>(null);
