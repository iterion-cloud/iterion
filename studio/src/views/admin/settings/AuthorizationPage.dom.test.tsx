// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { ApiError } from "@/api/client";
vi.mock("@/api/authorization",()=>({getAuthorization:vi.fn(),putAuthorization:vi.fn()}));
vi.mock("./SettingsScaffold",()=>({SettingsScaffold:({children,onSave,mutError}:{children:ReactNode;onSave:()=>void;mutError:string|null})=><div>{children}<button onClick={onSave}>Enregistrer</button>{mutError && <p role="alert">{mutError}</p>}</div>}));
import { getAuthorization,putAuthorization } from "@/api/authorization";
import AuthorizationPage from "./AuthorizationPage";
afterEach(()=>{cleanup();vi.clearAllMocks();});
it("preserves the editing revision on refresh and conflict without an automatic retry",async()=>{
 const initial={stored:{updated_at:"2026-12-06T00:00:00Z",updated_by:"root",overrides:{}},roles:["member"],configurable:["key.use"],defaults:[{definitions:[{action:"key.use",roles:["member"],owner:true,grantable:true}]}],effective:[]};
 vi.mocked(getAuthorization).mockResolvedValue(initial);
 vi.mocked(putAuthorization).mockRejectedValue(new ApiError(409,"reload policy"));
 const client=new QueryClient({defaultOptions:{queries:{retry:false}}});
 render(<QueryClientProvider client={client}><AuthorizationPage/></QueryClientProvider>);
 fireEvent.click(await screen.findByRole("checkbox",{name:"Clés : utiliser"}));
 client.setQueryData(["admin-authorization"],{...initial,stored:{...initial.stored,updated_at:"2026-12-06T01:00:00Z"}});
 fireEvent.click(screen.getByRole("button",{name:"Enregistrer"}));
 await waitFor(()=>expect(putAuthorization).toHaveBeenCalledTimes(1));
 expect(putAuthorization).toHaveBeenCalledWith({member:[]},initial.stored.updated_at);
 await screen.findByRole("alert");expect(getAuthorization).toHaveBeenCalledTimes(1);
});
