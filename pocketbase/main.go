package main

import (
	"fmt"
	"log"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
)

func main() {
	app := pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: "pocketbase/pb_data"})
	if err := app.Bootstrap(); err != nil {
		log.Fatal(err)
	}

	email, pass := "john@doe.com", "supersecret123"

	// create (only if missing, so it can be re-run)
	if _, err := app.FindAuthRecordByEmail("users", email); err != nil {
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			log.Fatal(err)
		}
		u := core.NewRecord(users)
		u.SetEmail(email)
		u.SetPassword(pass)
		if err := app.Save(u); err != nil {
			log.Fatal(err)
		}
		fmt.Println("created", u.Id)
	}

	// authenticate
	u, err := app.FindAuthRecordByEmail("users", email)
	if err != nil || !u.ValidatePassword(pass) {
		log.Fatal("invalid credentials")
	}
	token, err := u.NewAuthToken()
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("authenticated", u.Id, "\ntoken:", token)
}
