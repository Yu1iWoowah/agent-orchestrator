import { createContext, useContext } from "react";

const CloudChatContext = createContext(false);

export const CloudChatScope = CloudChatContext.Provider;

export function useCloudChat(): boolean {
	return useContext(CloudChatContext);
}
