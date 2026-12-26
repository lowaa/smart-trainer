# Smart Trainer

Because I'm too cheap to pay for zwift

## Usage

    cd smart-trainer-app
    go run cmd/smart_trainer.go


## Ride data

Each workout is saved as a CSV file in `~/.smart-trainer/rides`, with one row per second.
A blank value means that there was no reading from that sensor for the last 10 seconds.
Rides from test mode (`--test`) are saved in `~/.smart-trainer/rides/test`.
