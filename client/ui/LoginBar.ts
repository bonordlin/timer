// Copyright (C) 2026 Upphandling24
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

/**
 * Shows a login button to viewers, and the controls to logged-in users.
 *
 * This only decides what is shown: the server ignores commands from viewers.
 */
export async function showLogin(container: HTMLElement): Promise<void> {
    const bar = document.createElement("div");
    bar.className = "login-bar";
    container.appendChild(bar);

    const next = (): string => encodeURIComponent(window.location.pathname);

    const login = document.createElement("a");
    login.className = "login";
    login.href = "/auth/login";
    login.textContent = "Logga in för att styra";
    login.addEventListener("click", () => {
        login.href = `/auth/login?next=${next()}`;
    });
    bar.appendChild(login);

    const account = document.createElement("form");
    account.className = "account";
    account.method = "post";
    const email = document.createElement("span");
    const logout = document.createElement("button");
    logout.type = "submit";
    logout.textContent = "Logga ut";
    account.append(email, " · ", logout);
    account.addEventListener("submit", () => {
        account.action = `/auth/logout?next=${next()}`;
    });
    bar.appendChild(account);

    try {
        const response = await fetch("/auth/me", { cache: "no-store" });
        const me = (await response.json()) as {
            loggedIn: boolean;
            email: string;
        };
        email.textContent = me.email;
        document.body.classList.toggle("logged-out", !me.loggedIn);
    } catch {
        // stay in viewer mode
    }
}
