/**
 * @file metis serve: first-run setup of Duck-UI in a fresh browser.
 *
 * Theme: Duck-UI follows the operating system's dark mode when the user has
 * made no choice. metis serve opens in the light theme instead; see
 * applyDefaultTheme.
 *
 * Duck-UI asks for a profile before it shows the workspace. In a browser
 * with no profile this script adds one named "metis" (default avatar, no
 * password). Duck-UI opens the only passwordless profile at start without
 * any screen, so the user lands in the workspace. The new profile also gets
 * one saved query, an example of a SQL Server connection. A browser that
 * already has a profile is left alone.
 *
 * env.js loads this file with document.write, so it runs before Duck-UI's
 * deferred app module. Its IndexedDB open and its readwrite transaction are
 * then queued before Duck-UI's, and Duck-UI's read of the profiles waits for
 * the write. The database layout mirrors Duck-UI v2.6.1;
 * TestBundleProfileStore and TestBundleSavedQueryStore fail when a Duck-UI
 * bump changes it.
 */
(function () {
  "use strict";

  var DATABASE_NAME = "duck-ui-persistence";
  var DATABASE_VERSION = 2;
  // Store name -> key path, as Duck-UI's upgrade handler creates them. A new
  // database must get all of them: Duck-UI opens the same version and so
  // does not run its own upgrade.
  var STORES = {
    profiles: "id",
    settings: ["profile_id", "category", "key"],
    connections: "id",
    query_history: "id",
    workspace_state: "profile_id",
    ai_provider_configs: ["profile_id", "provider"],
    ai_conversations: "id",
    saved_queries: "id",
    dashboards: "id",
  };
  var PROFILE_NAME = "metis";
  var DEFAULT_AVATAR = "logo";
  var SAVED_QUERY_NAME = "SQL Server connection";
  // A local or test SQL Server usually has a self-signed certificate, and
  // without TrustServerCertificate the ATTACH fails to verify it.
  var SAVED_QUERY_SQL =
    "-- TrustServerCertificate=yes accepts a self-signed server certificate.\n" +
    "LOAD mssql;\n" +
    "ATTACH 'Server=host;Database=database;User Id=login;Password=password;TrustServerCertificate=yes' AS db (TYPE mssql, READ_ONLY);";
  // Duck-UI's folder for a query saved without one.
  var SAVED_QUERY_FOLDER = "default";
  var THEME_KEY = "vite-ui-theme";
  var DEFAULT_THEME = "light";

  /**
   * applyDefaultTheme makes the light theme the default. Duck-UI keeps the
   * theme in localStorage under THEME_KEY (and per profile in its database,
   * from where it copies the value back into localStorage when it loads the
   * profile), and with no value it follows prefers-color-scheme. Only a
   * missing value is replaced, so a choice made with the theme toggle, or
   * one already stored for the profile, stays. Duck-UI's own theme.js ran
   * before this script and may have added the dark class for the system
   * preference; its theme store fixes the class later, but removing it here
   * keeps the page from being dark until then.
   */
  function applyDefaultTheme() {
    try {
      if (localStorage.getItem(THEME_KEY) !== null) return;
      localStorage.setItem(THEME_KEY, DEFAULT_THEME);
      document.documentElement.classList.remove("dark");
    } catch (error) {
      console.error("metis: could not set the default theme:", error);
    }
  }

  /**
   * hasUnmigratedState reports whether the browser holds the localStorage
   * state of an older Duck-UI. Duck-UI moves it into the first profile it
   * creates on its own first-run screen, so metis must not create that
   * profile instead.
   * @returns {boolean}
   */
  function hasUnmigratedState() {
    return localStorage.getItem("duck-ui-storage") !== null && localStorage.getItem("duck-ui-migrated") !== "true";
  }

  /**
   * createStores adds the object stores Duck-UI expects that db lacks.
   * @param {IDBDatabase} db the database during its upgrade
   */
  function createStores(db) {
    Object.keys(STORES).forEach(function (name) {
      if (!db.objectStoreNames.contains(name)) db.createObjectStore(name, { keyPath: STORES[name] });
    });
  }

  /**
   * newProfile returns a profile row in the shape Duck-UI's createProfile
   * writes. Duck-UI creates the profile's encryption key when it first loads
   * a passwordless profile that has none.
   * @returns {object}
   */
  function newProfile() {
    var now = new Date().toISOString();
    return {
      id: crypto.randomUUID(),
      name: PROFILE_NAME,
      avatar_emoji: DEFAULT_AVATAR,
      has_password: false,
      password_verify_token: null,
      created_at: now,
      last_active: now,
    };
  }

  /**
   * newSavedQuery returns the example query row for the profile profileId,
   * in the shape Duck-UI's saved query create writes.
   * @param {string} profileId the id of the profile the query belongs to
   * @returns {object}
   */
  function newSavedQuery(profileId) {
    var now = new Date().toISOString();
    return {
      id: crypto.randomUUID(),
      profile_id: profileId,
      name: SAVED_QUERY_NAME,
      sql_text: SAVED_QUERY_SQL,
      description: null,
      tags: null,
      folder: SAVED_QUERY_FOLDER,
      created_at: now,
      updated_at: now,
    };
  }

  /**
   * onProfileCreated runs once, right after the metis profile was stored and
   * before Duck-UI reads it. db stays open until the transactions started
   * here end.
   * @param {IDBDatabase} db the open Duck-UI database
   * @param {object} profile the new profile row
   */
  function onProfileCreated(db, profile) {
    console.info("metis: created the profile " + JSON.stringify(profile.name) + " for this browser");
  }

  /**
   * addProfileIfNone adds the metis profile and its example saved query
   * when the profiles store is empty. The count and the adds share one
   * readwrite transaction, so two tabs opened at once still add one
   * profile, and the profile and the query are stored together or not at
   * all. The query is added only here, so a user who deletes or edits it
   * never gets it back.
   * @param {IDBDatabase} db the open Duck-UI database
   */
  function addProfileIfNone(db) {
    var transaction = db.transaction(["profiles", "saved_queries"], "readwrite");
    var profiles = transaction.objectStore("profiles");
    var created = null;
    var count = profiles.count();
    count.onsuccess = function () {
      if (count.result > 0) return;
      created = newProfile();
      profiles.add(created);
      transaction.objectStore("saved_queries").add(newSavedQuery(created.id));
    };
    transaction.oncomplete = function () {
      if (created) onProfileCreated(db, created);
      db.close();
    };
    transaction.onabort = function () {
      console.error("metis: could not create the metis profile:", transaction.error);
      db.close();
    };
  }

  /**
   * start opens Duck-UI's database and adds the profile. On any failure
   * Duck-UI shows its own profile screen as without metis.
   */
  function start() {
    if (hasUnmigratedState()) return;
    var request = indexedDB.open(DATABASE_NAME, DATABASE_VERSION);
    request.onupgradeneeded = function () {
      createStores(request.result);
    };
    request.onerror = function () {
      console.error("metis: could not open Duck-UI's storage to create the metis profile:", request.error);
    };
    request.onsuccess = function () {
      var db = request.result;
      // Never hold up a later Duck-UI that upgrades the database.
      db.onversionchange = function () {
        db.close();
      };
      addProfileIfNone(db);
    };
  }

  applyDefaultTheme();
  try {
    start();
  } catch (error) {
    console.error("metis: could not create the metis profile:", error);
  }
})();
