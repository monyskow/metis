// metis serve: stands in for Pyodide, which metis does not ship. env.js sets
// DUCK_UI_PYODIDE_BASE_URL to this folder, so a Python cell loads this module
// instead of reaching for cdn.jsdelivr.net, and shows this message.
throw new Error(
  "Python cells do not work in metis serve: it runs offline and does not ship the Pyodide runtime. " +
    "Click the cell's type badge to turn it into Markdown, or rewrite it as a SQL cell.",
);
