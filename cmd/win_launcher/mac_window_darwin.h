#ifndef LEGECLO_MAC_WINDOW_H
#define LEGECLO_MAC_WINDOW_H

// Must be called on the main thread. Returns after legecloQuit or when the user closes the window.
void legecloRunApp(const char *url, const char *lang, int width, int height, int minWidth, int minHeight);
void legecloShowError(const char *message);

// Safe to call from any thread while legecloRunApp is running.
void legecloShow(void);
void legecloHideForGame(int pid);
void legecloWake(void);
void legecloQuit(void);
int legecloActivate(int pid);

// Returns a string that the caller has to free, or NULL.
char *legecloPreferredLanguage(void);

#endif
